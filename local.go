package npmgo

import (
	"crypto/sha512"
	"encoding/base64"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// isLocal reports whether a package's source is a path on disk rather than
// something to download.
func isLocal(p Package) bool {
	return p.Link || isLocalRef(p.Resolved)
}

// localSource is a local dependency that has been found and verified.
type localSource struct {
	path  string // absolute path of the tarball or directory
	isDir bool
	data  []byte // tarball bytes; nil for a directory
}

// readLocal locates a local dependency, relative to root (the directory holding
// the lock file, which is what npm records these paths against). A tarball is
// read and verified against the lock's integrity when it carries one. Every
// failure is an error, so that an entry which cannot be installed is reported
// rather than left out.
func readLocal(p Package, root string) (localSource, error) {
	ref := strings.TrimPrefix(strings.TrimPrefix(p.Resolved, "file:"), "link:")
	if ref == "" {
		return localSource{}, fmt.Errorf("local dependency has no path in the lock file")
	}
	// file:///abs/path is the URL spelling of /abs/path.
	if strings.HasPrefix(ref, "//") {
		ref = "/" + strings.TrimLeft(ref, "/")
	}
	full := filepath.FromSlash(ref)
	if !filepath.IsAbs(full) {
		full = filepath.Join(root, full)
	}
	full, err := filepath.Abs(full)
	if err != nil {
		return localSource{}, fmt.Errorf("local dependency %q: %w", p.Resolved, err)
	}

	info, err := os.Stat(full)
	if err != nil {
		return localSource{}, fmt.Errorf("local dependency %q: %w", p.Resolved, err)
	}
	if info.IsDir() {
		if _, err := os.Stat(filepath.Join(full, "package.json")); err != nil {
			return localSource{}, fmt.Errorf("local dependency %q is not a package: %w", p.Resolved, err)
		}
		return localSource{path: full, isDir: true}, nil
	}

	data, err := os.ReadFile(full)
	if err != nil {
		return localSource{}, fmt.Errorf("local dependency %q: %w", p.Resolved, err)
	}
	if err := verifyIntegrity(data, p.Integrity); err != nil {
		return localSource{}, fmt.Errorf("local dependency %q: %w", p.Resolved, err)
	}
	return localSource{path: full, data: data}, nil
}

// installLocal installs a local dependency into node_modules. It runs on every
// install, without the already-installed shortcut: the source is checked each
// time, so an existing node_modules cannot hide a missing path, and a vendored
// tarball rebuilt under the same version is not left stale.
//
// A directory is installed as the lock file says npm installed it: a link entry
// becomes a symlink (npm's default, install-links=false), and a file: entry
// without one becomes a copy (install-links=true).
func installLocal(p Package, opts Options) (pkgStatus, error) {
	root := filepath.Dir(opts.LockfilePath)
	src, err := readLocal(p, root)
	if err != nil {
		return statusLocal, err
	}
	// Replacing a link removes what is at the target, so the target must be
	// exactly the place the lock names.
	if path.Clean(p.Path) != p.Path {
		return statusLocal, fmt.Errorf("unsafe install path in lock file")
	}
	target := installTarget(root, opts.TargetDir, p.Path)

	if src.isDir && p.Link {
		return linkPackage(src.path, target)
	}
	// Writing through a link left by an earlier install would modify its source.
	if err := removeLink(target); err != nil {
		return statusLocal, err
	}
	if src.isDir {
		if err := copyPackageDir(src.path, target); err != nil {
			return statusLocal, fmt.Errorf("copy %s: %w", src.path, err)
		}
		return statusLocal, nil
	}
	if err := extractPackage(src.data, target); err != nil {
		return statusLocal, fmt.Errorf("extract %s: %w", src.path, err)
	}
	return statusLocal, nil
}

// linkPackage makes target a relative symlink to src, as npm does, replacing
// whatever is there unless it is already that link.
func linkPackage(src, target string) (pkgStatus, error) {
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return statusLocal, err
	}
	rel, err := filepath.Rel(filepath.Dir(absTarget), src)
	if err != nil {
		return statusLocal, err
	}
	if cur, err := os.Readlink(target); err == nil && cur == rel {
		return statusSkipped, nil
	}
	if err := os.RemoveAll(target); err != nil {
		return statusLocal, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return statusLocal, err
	}
	if err := os.Symlink(rel, target); err != nil {
		return statusLocal, err
	}
	return statusLocal, nil
}

// removeLink removes target if it is a symlink, and leaves anything else alone.
func removeLink(target string) error {
	info, err := os.Lstat(target)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return nil
	}
	return os.Remove(target)
}

// walkPackageDir calls fn for each regular file of a package directory, with
// its slash-separated package-relative path. node_modules and .git are not part
// of a package, and are left out as npm pack leaves them out.
func walkPackageDir(dir string, fn func(rel, full string, mode fs.FileMode) error) error {
	// WalkDir does not follow a root that is itself a symlink.
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	return filepath.WalkDir(dir, func(full string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if full != dir && (d.Name() == "node_modules" || d.Name() == ".git") {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, full)
		if err != nil {
			return err
		}
		return fn(filepath.ToSlash(rel), full, info.Mode().Perm())
	})
}

// copyPackageDir copies a package directory's files into target.
func copyPackageDir(src, target string) error {
	return walkPackageDir(src, func(rel, full string, mode fs.FileMode) error {
		f, err := os.Open(full)
		if err != nil {
			return err
		}
		defer f.Close()
		return writeFile(filepath.Join(target, filepath.FromSlash(rel)), f, mode)
	})
}

// cacheLocal makes a local dependency available to a PackageIndex. A tarball is
// stored in the cache under its integrity, computed when the lock records none,
// and opened once so that a file which is no package fails here, by name,
// rather than as an unresolved import later. A directory is not cached: it is
// served from where it is, as a link would be, and read only if it is imported.
func cacheLocal(ca *cache, p Package, root string) (CachedPackage, error) {
	cp := CachedPackage{Name: packageName(p.Path), Version: p.Version, Integrity: p.Integrity}
	src, err := readLocal(p, root)
	if err != nil {
		return cp, err
	}
	if src.isDir {
		cp.Dir = src.path
		return cp, nil
	}
	if cp.Integrity == "" {
		sum := sha512.Sum512(src.data)
		cp.Integrity = "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
	}
	tpath, ok := ca.path(cp.Integrity)
	if !ok {
		return cp, fmt.Errorf("no usable integrity hash; cannot cache %q", p.Resolved)
	}
	if err := ca.put(cp.Integrity, src.data); err != nil {
		return cp, fmt.Errorf("cache write: %w", err)
	}
	r, err := OpenTarball(tpath)
	if err != nil {
		return cp, fmt.Errorf("local dependency %q: %w", p.Resolved, err)
	}
	if _, err := r.ReadPackageJSON(); err != nil {
		return cp, fmt.Errorf("local dependency %q: %w", p.Resolved, err)
	}
	cp.TarballPath = tpath
	return cp, nil
}
