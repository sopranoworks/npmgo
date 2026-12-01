// Package npmgo installs npm dependencies from a package-lock.json into a
// node_modules directory. It is pure Go with no external dependencies:
// parse the lock file, download tarballs from the registry (or a local
// content-addressed cache), verify their SHA-512 integrity, and extract
// them to disk.
package npmgo

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Options configures an Install.
type Options struct {
	LockfilePath string // default: "package-lock.json"
	TargetDir    string // default: "node_modules"
	CacheDir     string // default: "<user cache>/npmgo"; cache is keyed by integrity hash
	Registry     string // default: "https://registry.npmjs.org"
	Token        string // optional Bearer token for private registries
	Concurrency  int    // default: 8
	Production   bool   // skip devDependencies when true
	CacheOnly    bool   // download tarballs to cache without extracting (see CachePackages)

	// IgnoreScripts runs no lifecycle script, as npm's --ignore-scripts. Scripts
	// left unrun are logged. Without it, a dependency's scripts run only if the
	// project's package.json lists it in trustedDependencies, and an unlisted one
	// with an install script fails the install. In CacheOnly mode it lets a
	// package with an install script be bundled as it is.
	IgnoreScripts bool

	Timeout time.Duration

	// Logf, when set, receives human-readable progress lines, including
	// per-package cache/download/skip status. It may be called
	// concurrently and must be safe for concurrent use.
	Logf func(format string, args ...any)
}

func (o *Options) applyDefaults() {
	if o.LockfilePath == "" {
		o.LockfilePath = "package-lock.json"
	}
	if o.TargetDir == "" {
		o.TargetDir = "node_modules"
	}
	if o.Registry == "" {
		o.Registry = defaultRegistry
	}
	if o.Concurrency <= 0 {
		o.Concurrency = 8
	}
	if o.CacheDir == "" {
		if d, err := os.UserCacheDir(); err == nil {
			o.CacheDir = filepath.Join(d, "npmgo")
		}
	}
}

func (o *Options) logf(format string, args ...any) {
	if o.Logf != nil {
		o.Logf(format, args...)
	}
}

// pkgStatus records how a package was satisfied during an install.
type pkgStatus int

const (
	statusSkipped    pkgStatus = iota // already installed at the wanted version
	statusCached                      // tarball read from the local cache
	statusDownloaded                  // tarball fetched over HTTP
	statusLocal                       // installed from a local path (file: or link)
)

// Install reads the lock file referenced by opts, then resolves every
// (non-skipped) package: packages already installed at the correct version
// are skipped, otherwise the tarball is taken from the cache or downloaded,
// verified, cached, and extracted into opts.TargetDir. Local dependencies are
// installed from their path, relative to the lock file (see installLocal).
// Lifecycle scripts then run as npm runs them, unless opts.IgnoreScripts says
// otherwise (see builder); a script needs node on PATH. A dependency's scripts
// run only if package.json lists it in trustedDependencies, and a dependency with
// an install script that is not listed fails the install before anything is
// unpacked (see checkTrusted). The project's own scripts always run.
//
// Optional-dependency failures are logged and tolerated; any other package
// failure aborts the install and is returned.
func Install(opts Options) error {
	opts.applyDefaults()

	data, err := os.ReadFile(opts.LockfilePath)
	if err != nil {
		return fmt.Errorf("read lockfile: %w", err)
	}
	pkgs, err := ParseLockfile(data)
	if err != nil {
		return err
	}
	trusted, err := readTrusted(filepath.Dir(opts.LockfilePath))
	if err != nil {
		return err
	}
	trusted.reportStale(pkgs, opts)

	work := make([]Package, 0, len(pkgs))
	for _, p := range pkgs {
		if opts.Production && p.Dev {
			continue
		}
		work = append(work, p)
	}
	total := len(work)
	opts.logf("npmgo install — %d package(s)", total)

	c := newClient(RegistryConfig{URL: opts.Registry, Token: opts.Token}, opts.Timeout)
	ca := newCache(opts.CacheDir)

	// A dependency's scripts run only if the project trusts it. One that has an
	// install script and is not trusted stops the install here, before anything
	// is unpacked or run.
	if !opts.IgnoreScripts {
		if err := checkTrusted(c, ca, work, trusted, lockRecordsScripts(data), opts); err != nil {
			return err
		}
	}

	// The project's preinstall comes before anything is unpacked, so it cannot
	// rely on node_modules; npm documents it so.
	b := newBuilder(opts)
	b.trusted = trusted
	if err := b.runRootEvents("preinstall"); err != nil {
		return err
	}

	var (
		sem        = make(chan struct{}, opts.Concurrency)
		wg         sync.WaitGroup
		mu         sync.Mutex
		firstErr   error
		fresh      = make(map[string]bool)
		cached     atomic.Int64
		downloaded atomic.Int64
		local      atomic.Int64
		skipped    atomic.Int64
	)

	for _, p := range work {
		// A bundled package arrives with its parent; it is checked below.
		if p.InBundle {
			continue
		}
		mu.Lock()
		aborted := firstErr != nil
		mu.Unlock()
		if aborted {
			break
		}

		wg.Add(1)
		sem <- struct{}{}
		go func(p Package) {
			defer wg.Done()
			defer func() { <-sem }()

			target := installTarget(filepath.Dir(opts.LockfilePath), opts.TargetDir, p.Path)
			_, statErr := os.Stat(filepath.Join(target, "package.json"))
			st, err := installOne(c, ca, p, opts)
			if statErr != nil {
				mu.Lock()
				fresh[p.Path] = true
				mu.Unlock()
			}
			name := packageName(p.Path)
			if err != nil {
				if p.Optional {
					opts.logf("  ⚠ %s@%s skipped (optional): %v", name, p.Version, err)
					return
				}
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("%s: %w", p.Path, err)
				}
				mu.Unlock()
				return
			}
			switch st {
			case statusSkipped:
				skipped.Add(1)
				opts.logf("  ✓ %s@%s (already installed)", name, p.Version)
			case statusCached:
				cached.Add(1)
				opts.logf("  ✓ %s@%s (cached)", name, p.Version)
			case statusDownloaded:
				downloaded.Add(1)
				opts.logf("  ✓ %s@%s (installed)", name, p.Version)
			case statusLocal:
				local.Add(1)
				opts.logf("  ✓ %s@%s (local)", name, p.Version)
			}
		}(p)
	}
	wg.Wait()

	if firstErr != nil {
		return firstErr
	}
	if err := checkBundled(work, opts); err != nil {
		return err
	}
	if err := b.buildPackages(work, fresh); err != nil {
		return err
	}
	if err := b.runRootEvents(rootEvents...); err != nil {
		return err
	}
	opts.logf("Done: %d packages (%d cached, %d downloaded, %d local, %d already installed)",
		total, cached.Load(), downloaded.Load(), local.Load(), skipped.Load())
	return nil
}

// checkBundled confirms that each bundled package came out of its parent's
// tarball, which is the only place it can come from.
func checkBundled(work []Package, opts Options) error {
	root := filepath.Dir(opts.LockfilePath)
	for _, p := range work {
		if !p.InBundle {
			continue
		}
		target := installTarget(root, opts.TargetDir, p.Path)
		if _, err := os.Stat(filepath.Join(target, "package.json")); err == nil {
			opts.logf("  ✓ %s@%s (bundled)", packageName(p.Path), p.Version)
			continue
		}
		if p.Optional {
			opts.logf("  ⚠ %s@%s skipped (optional): not in its parent's bundle", packageName(p.Path), p.Version)
			continue
		}
		return fmt.Errorf("%s: bundled package is not in its parent's tarball", p.Path)
	}
	return nil
}

// installOne resolves a single package: skip if already installed at the
// wanted version, else obtain the tarball (cache hit or download), cache a
// freshly downloaded tarball, and extract. Local dependencies go through
// installLocal, and a source that cannot be installed is an error.
func installOne(c *client, ca *cache, p Package, opts Options) (pkgStatus, error) {
	if isLocal(p) {
		return installLocal(p, opts)
	}

	target := installTarget(filepath.Dir(opts.LockfilePath), opts.TargetDir, p.Path)

	// A link left by an earlier install: what replaces it must not be written
	// through it into the linked directory.
	if err := removeLink(target); err != nil {
		return statusDownloaded, err
	}
	if isGitURL(p.Resolved) {
		return installGit(c, ca, p, target)
	}
	if alreadyInstalled(target, p.Version) {
		return statusSkipped, nil
	}

	p, err := c.resolveSource(p)
	if err != nil {
		return statusDownloaded, err
	}

	if data, ok := ca.get(p.Integrity); ok {
		if err := extractPackage(data, target); err != nil {
			return statusCached, fmt.Errorf("extract: %w", err)
		}
		return statusCached, nil
	}

	opts.logf("  ↓ %s@%s (downloading)", packageName(p.Path), p.Version)
	data, err := c.downloadTarball(p.Resolved, p.Integrity)
	if err != nil {
		return statusDownloaded, err
	}
	if err := ca.put(p.Integrity, data); err != nil {
		opts.logf("  ⚠ cache write %s: %v", p.Path, err) // non-fatal
	}
	if err := extractPackage(data, target); err != nil {
		return statusDownloaded, fmt.Errorf("extract: %w", err)
	}
	return statusDownloaded, nil
}

// installGit installs a git dependency from the cache, through the same path
// CachePackages uses. It has no already-installed shortcut: a git package's
// version often stays the same from one commit to the next, and the commit in
// the lock is the one that must be on disk. A cached one costs only the extraction.
func installGit(c *client, ca *cache, p Package, target string) (pkgStatus, error) {
	tpath, st, err := ensureCachedGit(c, ca, p)
	if err != nil {
		return statusDownloaded, err
	}
	data, err := os.ReadFile(tpath)
	if err != nil {
		return st, err
	}
	if err := extractPackage(data, target); err != nil {
		return st, fmt.Errorf("extract: %w", err)
	}
	return st, nil
}

// alreadyInstalled reports whether targetPath holds a package.json whose
// version matches wantVersion. An empty wantVersion (no recorded version)
// is never considered already installed, so it is always (re)extracted.
func alreadyInstalled(targetPath, wantVersion string) bool {
	if wantVersion == "" {
		return false
	}
	data, err := os.ReadFile(filepath.Join(targetPath, "package.json"))
	if err != nil {
		return false
	}
	var pj struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &pj); err != nil {
		return false
	}
	return pj.Version == wantVersion
}

// installTarget maps a lockfile path ("node_modules/react" or a nested
// "node_modules/a/node_modules/b") onto opts.TargetDir by replacing the
// leading "node_modules/" segment with TargetDir. Any other path is a
// dependency of a workspace or linked directory ("web/node_modules/react"); it
// stays where the lock puts it, under root, since that is where Node looks for
// it from the directory's real path.
func installTarget(root, targetDir, lockPath string) string {
	if rel, ok := strings.CutPrefix(lockPath, "node_modules/"); ok {
		return filepath.Join(targetDir, filepath.FromSlash(rel))
	}
	return filepath.Join(root, filepath.FromSlash(lockPath))
}

// packageName extracts the package name from a lockfile install path,
// e.g. "node_modules/a/node_modules/@scope/b" -> "@scope/b".
func packageName(lockPath string) string {
	idx := strings.LastIndex(lockPath, "node_modules/")
	if idx < 0 {
		return lockPath
	}
	return lockPath[idx+len("node_modules/"):]
}
