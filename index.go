package npmgo

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// CachedPackage describes one package whose tarball lives in the cache but
// is not extracted to a node_modules directory. A local directory dependency
// has no tarball; it is read from Dir.
type CachedPackage struct {
	Name        string // import name, e.g. "react" or "@scope/pkg"
	Version     string
	TarballPath string // path to the .tgz in the cache
	Dir         string // local directory dependency's path; TarballPath is empty
	Subdir      string // package-relative directory of a bundled package inside TarballPath or Dir's parent package
	Integrity   string

	prepared bool // a git or directory dependency, which npm would prepare from source
}

// PackageIndex maps import names to their cached tarballs and lazily opens
// (and caches) a TarballReader per package for module resolution. It is safe
// for concurrent use.
type PackageIndex struct {
	Packages map[string]CachedPackage

	mu      sync.Mutex
	readers map[string]*TarballReader

	ignoreScripts bool     // a package with an install script is served regardless
	trusted       trustSet // the project's trustedDependencies, for the message
}

// CachePackages parses the lock file and ensures every (non-skipped) package
// tarball is present in the cache, downloading and verifying as needed. It
// never extracts to disk and creates no node_modules directory. The returned
// PackageIndex maps each package's import name to its cached tarball, or to
// its directory for a local directory dependency (see cacheLocal).
//
// There is no node_modules here for a package's install script to run in, so a
// package with one cannot be built. It is cached like any other, since most are
// tooling that is never imported, and fails by name when it is imported: see
// ImportError. opts.IgnoreScripts serves it unbuilt instead.
//
// CachePackages forces CacheOnly behaviour regardless of opts.CacheOnly.
func CachePackages(opts Options) (*PackageIndex, error) {
	opts.CacheOnly = true
	opts.applyDefaults()
	if opts.CacheDir == "" {
		return nil, fmt.Errorf("CachePackages requires a cache directory")
	}

	pkgs, err := ParseLockfileFile(opts.LockfilePath)
	if err != nil {
		return nil, err
	}
	trusted, err := readTrusted(filepath.Dir(opts.LockfilePath))
	if err != nil {
		return nil, err
	}
	indexed := dedupePackages(pkgs)
	pkgs = fetchList(indexed, pkgs)

	c := newClient(RegistryConfig{URL: opts.Registry, Token: opts.Token}, opts.Timeout)
	ca := newCache(opts.CacheDir)

	var (
		sem        = make(chan struct{}, opts.Concurrency)
		wg         sync.WaitGroup
		mu         sync.Mutex
		firstErr   error
		cached     atomic.Int64
		downloaded atomic.Int64
		local      atomic.Int64
		results    = make(map[string]CachedPackage, len(pkgs))
	)

	for _, p := range pkgs {
		// A bundled package is read from its parent's tarball, below.
		if p.InBundle || (opts.Production && p.Dev) {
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

			cp, st, err := cachePackage(c, ca, p, filepath.Dir(opts.LockfilePath))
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
			mu.Lock()
			results[p.Path] = cp
			mu.Unlock()
			switch st {
			case statusCached:
				cached.Add(1)
				opts.logf("  ✓ %s@%s (cached)", name, p.Version)
			case statusLocal:
				local.Add(1)
				opts.logf("  ✓ %s@%s (local)", name, p.Version)
			default:
				downloaded.Add(1)
				opts.logf("  ✓ %s@%s (downloaded)", name, p.Version)
			}
		}(p)
	}
	wg.Wait()

	if firstErr != nil {
		return nil, firstErr
	}

	idx := &PackageIndex{
		Packages:      make(map[string]CachedPackage),
		readers:       make(map[string]*TarballReader),
		ignoreScripts: opts.IgnoreScripts,
		trusted:       trusted,
	}
	// dedupePackages already collapsed each import name to a single entry, so
	// names here are unique.
	for _, p := range indexed {
		if opts.Production && p.Dev {
			continue
		}
		if p.InBundle {
			cp, err := bundledPackage(p, results)
			if err != nil {
				if p.Optional {
					opts.logf("  ⚠ %s@%s skipped (optional): %v", packageName(p.Path), p.Version, err)
					continue
				}
				return nil, fmt.Errorf("%s: %w", p.Path, err)
			}
			idx.Packages[cp.Name] = cp
			opts.logf("  ✓ %s@%s (bundled)", cp.Name, p.Version)
			continue
		}
		if cp, ok := results[p.Path]; ok {
			idx.Packages[cp.Name] = cp
		}
	}

	opts.logf("Cached: %d packages (%d cached, %d downloaded, %d local)", len(idx.Packages), cached.Load(), downloaded.Load(), local.Load())
	return idx, nil
}

// fetchList adds to kept the parents that bundled packages need, which
// deduplication may have dropped under a name another entry won.
func fetchList(kept, all []Package) []Package {
	have := make(map[string]bool, len(kept))
	for _, p := range kept {
		have[p.Path] = true
	}
	out := kept
	for _, p := range kept {
		if !p.InBundle || p.BundledIn == "" || have[p.BundledIn] {
			continue
		}
		for _, q := range all {
			if q.Path == p.BundledIn {
				have[q.Path] = true
				out = append(out, q)
				break
			}
		}
	}
	return out
}

// bundledPackage locates a bundled package inside its parent, which has been
// fetched into results. It is served from there and from nowhere else: the
// registry may hold something else, or anything, under the same name.
func bundledPackage(p Package, results map[string]CachedPackage) (CachedPackage, error) {
	cp := CachedPackage{Name: packageName(p.Path), Version: p.Version, Integrity: p.Integrity}
	parent, ok := results[p.BundledIn]
	if p.BundledIn == "" || !ok {
		return cp, fmt.Errorf("bundled package has no parent to come from")
	}
	cp.Subdir = strings.TrimPrefix(p.Path, p.BundledIn+"/")
	cp.TarballPath, cp.Dir = parent.TarballPath, parent.Dir

	if cp.Dir != "" {
		cp.Dir = filepath.Join(cp.Dir, filepath.FromSlash(cp.Subdir))
		cp.Subdir = ""
		if _, err := os.Stat(filepath.Join(cp.Dir, "package.json")); err != nil {
			return cp, fmt.Errorf("bundled package is not in its parent: %w", err)
		}
		return cp, nil
	}
	r, err := OpenTarball(cp.TarballPath)
	if err != nil {
		return cp, err
	}
	if !r.has(cp.Subdir + "/package.json") {
		return cp, fmt.Errorf("bundled package is not in its parent's tarball")
	}
	return cp, nil
}

// dedupePackages collapses lockfile entries that share an import name down to
// the single best entry to download. The index is flat by import name, so at
// most one version of a name can be served; an entry that already carries a
// resolved tarball URL is preferred (no registry lookup, authoritative), and
// among equals the shallowest (hoisted) install path wins. The result is
// sorted by path for deterministic downloads and logs.
func dedupePackages(pkgs []Package) []Package {
	best := make(map[string]int, len(pkgs))
	for i := range pkgs {
		name := packageName(pkgs[i].Path)
		if j, seen := best[name]; !seen || betterPackage(pkgs[i], pkgs[j]) {
			best[name] = i
		}
	}
	out := make([]Package, 0, len(best))
	for _, i := range best {
		out = append(out, pkgs[i])
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Path < out[b].Path })
	return out
}

// betterPackage reports whether a is a better download source than b for the
// same import name: a directly-resolved entry beats one needing a registry
// lookup, a bundled package needs no lookup at all, then a shallower install
// path beats a more deeply nested one.
func betterPackage(a, b Package) bool {
	direct := func(p Package) bool { return p.Resolved != "" || p.InBundle }
	if direct(a) != direct(b) {
		return direct(a)
	}
	if (a.Resolved != "") != (b.Resolved != "") {
		return a.Resolved != ""
	}
	return pkgDepth(a.Path) < pkgDepth(b.Path)
}

// cachePackage makes one package available to the index, from its local path
// or through the cache. root is the directory holding the lock file.
func cachePackage(c *client, ca *cache, p Package, root string) (CachedPackage, pkgStatus, error) {
	if isLocal(p) {
		cp, err := cacheLocal(ca, p, root)
		cp.prepared = cp.Dir != ""
		return cp, statusLocal, err
	}
	tpath, st, err := ensureCached(c, ca, p)
	return CachedPackage{
		Name:        packageName(p.Path),
		Version:     p.Version,
		TarballPath: tpath,
		Integrity:   p.Integrity,
		prepared:    isGitURL(p.Resolved),
	}, st, err
}

// ensureCached makes sure a package's tarball is in the content-addressed
// cache, downloading and verifying it on a miss, and returns its cache path.
func ensureCached(c *client, ca *cache, p Package) (string, pkgStatus, error) {
	// Dependencies installed straight from a commit carry a git+ URL and no
	// registry integrity; they are fetched and repacked as a standard npm
	// tarball rather than looked up on the registry.
	if isGitURL(p.Resolved) {
		return ensureCachedGit(c, ca, p)
	}
	p, err := c.resolveSource(p)
	if err != nil {
		return "", 0, err
	}

	tpath, addressable := ca.path(p.Integrity)
	if !addressable {
		return "", 0, fmt.Errorf("no usable integrity hash; cannot cache %q", p.Resolved)
	}
	if _, err := os.Stat(tpath); err == nil {
		return tpath, statusCached, nil
	}
	data, err := c.downloadTarball(p.Resolved, p.Integrity)
	if err != nil {
		return "", 0, err
	}
	if err := ca.put(p.Integrity, data); err != nil {
		return "", 0, fmt.Errorf("cache write: %w", err)
	}
	return tpath, statusDownloaded, nil
}

// ensureCachedGit resolves a git+ dependency: it fetches the pinned commit,
// extracts the package's subtree (the one the URL names, or the one matching the
// lockfile name for a monorepo), repacks it as a standard npm tarball, and stores
// it in the cache. The cache key is derived from the commit, package name and
// subdirectory, so a second run is a plain cache hit with no fetch.
func ensureCachedGit(c *client, ca *cache, p Package) (string, pkgStatus, error) {
	ref, err := parseGitURL(p.Resolved)
	if err != nil {
		return "", 0, err
	}
	name := p.Name
	if name == "" {
		name = packageName(p.Path)
	}

	key := gitCacheKey(ref.commit, name, ref.subdir)
	tpath, ok := ca.path(key)
	if !ok {
		return "", 0, fmt.Errorf("cache unavailable; cannot cache git dependency %q", p.Resolved)
	}
	if _, err := os.Stat(tpath); err == nil {
		return tpath, statusCached, nil
	}

	repoTarball, err := c.fetchGitTree(ref)
	if err != nil {
		return "", 0, fmt.Errorf("git dependency %q: %w", p.Resolved, err)
	}
	npmTarball, err := repackGitSubdir(repoTarball, name, ref)
	if err != nil {
		return "", 0, fmt.Errorf("repack git dependency %q: %w", p.Resolved, err)
	}
	if err := ca.put(key, npmTarball); err != nil {
		return "", 0, fmt.Errorf("cache write: %w", err)
	}
	return tpath, statusDownloaded, nil
}

// Reader returns the (cached) TarballReader for a package by import name. A
// package with an install script that cannot run here is an error, naming the
// package and the script, unless the index ignores scripts.
func (idx *PackageIndex) Reader(name string) (*TarballReader, error) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if r, ok := idx.readers[name]; ok {
		return r, nil
	}
	cp, ok := idx.Packages[name]
	if !ok {
		return nil, fmt.Errorf("package not in index: %s", name)
	}
	var r *TarballReader
	var err error
	if cp.Dir != "" {
		r, err = openDir(cp.Dir)
	} else {
		r, err = OpenTarball(cp.TarballPath)
	}
	if err != nil {
		return nil, err
	}
	if cp.Subdir != "" {
		r = r.sub(cp.Subdir)
	}
	if !idx.ignoreScripts {
		if err := checkUnbuilt(name, r, cp.prepared, idx.trusted[name]); err != nil {
			return nil, err
		}
	}
	idx.readers[name] = r
	return r, nil
}

// checkUnbuilt fails for a package whose install script CacheOnly mode cannot run.
// Trust does not change that, and the message says whether the package is in
// the project's trustedDependencies, which npmgo install would need.
func checkUnbuilt(name string, r *TarballReader, prepared, trusted bool) error {
	pj, err := r.ReadPackageJSON()
	if err != nil {
		return nil // no manifest to hold a script; resolution reports the rest
	}
	event, script := unrunScript(pj, r.has, prepared)
	if event == "" {
		return nil
	}
	install := "install it with npmgo install after adding it to trustedDependencies in package.json"
	trust := "it is not in package.json trustedDependencies"
	if trusted {
		install = "install it with npmgo install"
		trust = "it is in package.json trustedDependencies, but no script runs in CacheOnly mode"
	}
	return fmt.Errorf("package %q has a %s script (%q), which cannot run without node_modules, so it may be incomplete (%s); "+
		"%s, or set IgnoreScripts to bundle it as it is", name, event, script, trust, install)
}

// ImportError reports why a bare import of a package in the index cannot be
// served. ResolveImport reports a miss so that a caller can fall back to another
// resolver; a package that is here but must not be used should instead stop the
// build, by name. It is nil for a package the index does not hold.
func (idx *PackageIndex) ImportError(spec string) error {
	name, _ := splitSpecifier(spec)
	if _, ok := idx.Packages[name]; !ok {
		return nil
	}
	_, err := idx.Reader(name)
	return err
}

// ResolveImport resolves an import specifier to a concrete file inside a
// cached package. For a bare specifier ("react", "react/jsx-runtime",
// "@scope/pkg") the entry is resolved from the target package's package.json.
// For a relative specifier ("./x", "../y") it is resolved within the
// importer's package (importerPkg / importerDir).
//
// It returns the resolved package import name, the package-relative file
// path, and whether resolution succeeded. A miss (e.g. an unknown package)
// returns ok=false so the caller can fall back to default resolution.
func (idx *PackageIndex) ResolveImport(spec, importerPkg, importerDir string) (pkg, file string, ok bool) {
	if isRelative(spec) {
		if importerPkg == "" {
			return "", "", false
		}
		r, err := idx.Reader(importerPkg)
		if err != nil {
			return "", "", false
		}
		candidate := path.Join(importerDir, spec)
		resolved, ok := resolveFile(r, candidate)
		return importerPkg, resolved, ok
	}

	name, subpath := splitSpecifier(spec)
	r, err := idx.Reader(name)
	if err != nil {
		return "", "", false
	}
	pj, err := r.ReadPackageJSON()
	if err != nil {
		return "", "", false
	}
	var entry string
	if subpath == "" {
		entry = pj.mainEntry()
	} else {
		entry = pj.subpathEntry(subpath)
	}
	resolved, ok := resolveFile(r, entry)
	return name, resolved, ok
}

// ResolvePackageImport resolves a Node.js internal import specifier (one
// starting with "#") against the importing package's package.json "imports"
// map, returning a file within that same package. A miss returns ok=false.
func (idx *PackageIndex) ResolvePackageImport(spec, importerPkg string) (pkg, file string, ok bool) {
	if importerPkg == "" {
		return "", "", false
	}
	r, err := idx.Reader(importerPkg)
	if err != nil {
		return "", "", false
	}
	pj, err := r.ReadPackageJSON()
	if err != nil {
		return "", "", false
	}
	entry, ok := pj.importsEntry(spec)
	if !ok {
		return "", "", false
	}
	resolved, ok := resolveFile(r, entry)
	return importerPkg, resolved, ok
}

// resolveFile turns a resolution candidate into an existing file in the
// tarball, mirroring Node's file/directory resolution: the path as-is, then
// common extensions, then — when the candidate is a directory — a nested
// package.json's entry, and finally an index file.
func resolveFile(r *TarballReader, candidate string) (string, bool) {
	candidate = normalizeTarPath(candidate)
	if candidate == "" {
		candidate = "index.js"
	}
	if resolved, ok := resolveAsFile(r, candidate); ok {
		return resolved, true
	}
	// Directory resolution: honor a nested package.json's main entry (used by
	// packages that expose a subpath via a redirect dir, e.g. "pkg/constants"
	// -> "constants/package.json" -> "../dist/constants.js"), then index.*.
	if data, err := r.ReadFile(path.Join(candidate, "package.json")); err == nil {
		var pj PackageJSON
		if json.Unmarshal(data, &pj) == nil {
			target := path.Join(candidate, pj.mainEntry())
			if resolved, ok := resolveAsFile(r, target); ok {
				return resolved, true
			}
		}
	}
	return resolveAsFile(r, path.Join(candidate, "index"))
}

// resolveAsFile tries a candidate as a concrete file: as-is first, then with
// each of Node's implicit extensions.
func resolveAsFile(r *TarballReader, candidate string) (string, bool) {
	candidate = normalizeTarPath(candidate)
	for _, ext := range []string{"", ".js", ".cjs", ".mjs", ".json", ".ts", ".tsx"} {
		if r.has(candidate + ext) {
			return normalizeTarPath(candidate + ext), true
		}
	}
	return "", false
}

func isRelative(spec string) bool {
	return strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../")
}

// pkgDepth counts how deeply a lockfile path is nested (number of
// node_modules segments): "node_modules/react" -> 1,
// "node_modules/a/node_modules/b" -> 2.
func pkgDepth(lockPath string) int {
	return strings.Count(lockPath, "node_modules/")
}
