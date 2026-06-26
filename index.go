package npmgo

import (
	"fmt"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
)

// CachedPackage describes one package whose tarball lives in the cache but
// is not extracted to a node_modules directory.
type CachedPackage struct {
	Name        string // import name, e.g. "react" or "@scope/pkg"
	Version     string
	TarballPath string // path to the .tgz in the cache
	Integrity   string
}

// PackageIndex maps import names to their cached tarballs and lazily opens
// (and caches) a TarballReader per package for module resolution. It is safe
// for concurrent use.
type PackageIndex struct {
	Packages map[string]CachedPackage

	mu      sync.Mutex
	readers map[string]*TarballReader
}

// CachePackages parses the lock file and ensures every (non-skipped) package
// tarball is present in the cache, downloading and verifying as needed. It
// never extracts to disk and creates no node_modules directory. The returned
// PackageIndex maps each package's import name to its cached tarball.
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

	c := newClient(RegistryConfig{URL: opts.Registry, Token: opts.Token}, opts.Timeout)
	ca := newCache(opts.CacheDir)

	var (
		sem        = make(chan struct{}, opts.Concurrency)
		wg         sync.WaitGroup
		mu         sync.Mutex
		firstErr   error
		cached     atomic.Int64
		downloaded atomic.Int64
		results    = make([]CachedPackage, len(pkgs))
		ok         = make([]bool, len(pkgs))
	)

	for i, p := range pkgs {
		if opts.Production && p.Dev {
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
		go func(i int, p Package) {
			defer wg.Done()
			defer func() { <-sem }()

			tpath, st, err := ensureCached(c, ca, p)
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
			results[i] = CachedPackage{Name: name, Version: p.Version, TarballPath: tpath, Integrity: p.Integrity}
			ok[i] = true
			if st == statusCached {
				cached.Add(1)
				opts.logf("  ✓ %s@%s (cached)", name, p.Version)
			} else {
				downloaded.Add(1)
				opts.logf("  ✓ %s@%s (downloaded)", name, p.Version)
			}
		}(i, p)
	}
	wg.Wait()

	if firstErr != nil {
		return nil, firstErr
	}

	idx := &PackageIndex{
		Packages: make(map[string]CachedPackage),
		readers:  make(map[string]*TarballReader),
	}
	// Prefer the top-level (shallowest) entry when a name appears at multiple
	// nesting depths, so bare imports resolve to the hoisted version.
	for i := range pkgs {
		if !ok[i] {
			continue
		}
		cp := results[i]
		if existing, dup := idx.Packages[cp.Name]; dup {
			if pkgDepth(pkgs[i].Path) >= pkgDepth("node_modules/"+existing.Name) {
				continue
			}
		}
		idx.Packages[cp.Name] = cp
	}

	opts.logf("Cached: %d packages (%d cached, %d downloaded)", len(idx.Packages), cached.Load(), downloaded.Load())
	return idx, nil
}

// ensureCached makes sure a package's tarball is in the content-addressed
// cache, downloading and verifying it on a miss, and returns its cache path.
func ensureCached(c *client, ca *cache, p Package) (string, pkgStatus, error) {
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

// Reader returns the (cached) TarballReader for a package by import name.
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
	r, err := OpenTarball(cp.TarballPath)
	if err != nil {
		return nil, err
	}
	idx.readers[name] = r
	return r, nil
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

// resolveFile turns a resolution candidate into an existing file in the
// tarball, trying the path as-is, then common extensions, then an index
// file — mirroring Node's file/directory resolution.
func resolveFile(r *TarballReader, candidate string) (string, bool) {
	candidate = normalizeTarPath(candidate)
	if candidate == "" {
		candidate = "index.js"
	}
	tries := []string{
		candidate,
		candidate + ".js",
		candidate + ".cjs",
		candidate + ".mjs",
		candidate + ".json",
		candidate + "/index.js",
		candidate + "/index.cjs",
		candidate + "/index.json",
	}
	for _, t := range tries {
		if r.has(t) {
			return normalizeTarPath(t), true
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
