package npmgo

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// trustSet is the project's package.json trustedDependencies: the dependencies
// whose lifecycle scripts may run. It is the field Bun reads, an array of
// package names. There is no built-in list: a project with none trusts nothing.
type trustSet map[string]bool

// readTrusted reads trustedDependencies from the package.json beside the lock.
// A project with no package.json, or none of the field, trusts no dependency.
func readTrusted(root string) (trustSet, error) {
	data, err := os.ReadFile(filepath.Join(root, "package.json"))
	if os.IsNotExist(err) {
		return trustSet{}, nil
	}
	if err != nil {
		return nil, err
	}
	var pj struct {
		Trusted json.RawMessage `json:"trustedDependencies"`
	}
	if err := json.Unmarshal(data, &pj); err != nil {
		return nil, fmt.Errorf("package.json: %w", err)
	}
	set := trustSet{}
	if len(pj.Trusted) == 0 || string(pj.Trusted) == "null" {
		return set, nil
	}
	var names []string
	if err := json.Unmarshal(pj.Trusted, &names); err != nil {
		return nil, fmt.Errorf("package.json: trustedDependencies must be an array of package names: %w", err)
	}
	for _, n := range names {
		set[n] = true
	}
	return set, nil
}

// trustName is the name a package is trusted by: its published name, which an
// alias's install path does not show, as Bun has it.
func trustName(p Package) string {
	if p.Name != "" {
		return p.Name
	}
	return packageName(p.Path)
}

func (t trustSet) has(p Package) bool { return t[trustName(p)] }

// reportStale logs each listed name that matches no package of the lock.
func (t trustSet) reportStale(pkgs []Package, opts Options) {
	known := make(map[string]bool, len(pkgs))
	for _, p := range pkgs {
		known[trustName(p)] = true
		known[packageName(p.Path)] = true
	}
	var stale []string
	for name := range t {
		if !known[name] {
			stale = append(stale, name)
		}
	}
	sort.Strings(stale)
	for _, name := range stale {
		opts.logf("  ⚠ trustedDependencies: %q matches no package in the lock file", name)
	}
}

// untrustedScript is a dependency outside trustedDependencies that carries a
// script npmgo would run.
type untrustedScript struct {
	path, name, event, script string
}

func (u untrustedScript) String() string {
	if u.script == "" {
		return fmt.Sprintf("%s (%s): %s", u.name, u.path, u.event)
	}
	return fmt.Sprintf("%s (%s): %s script %q", u.name, u.path, u.event, u.script)
}

// untrustedError names every untrusted dependency with a script, and the two
// ways on.
func untrustedError(found []untrustedScript, when string) error {
	sort.Slice(found, func(i, j int) bool { return found[i].path < found[j].path })
	lines := make([]string, len(found))
	for i, u := range found {
		lines[i] = "  " + u.String()
	}
	return fmt.Errorf("%d dependenc%s with install scripts not in package.json trustedDependencies%s:\n%s\n"+
		"add each package you trust to \"trustedDependencies\" in package.json, "+
		"or use --ignore-scripts (Options.IgnoreScripts) to install with no scripts at all",
		len(found), map[bool]string{true: "y", false: "ies"}[len(found) == 1], when, strings.Join(lines, "\n"))
}

// manifestOf reads the package.json of a package made available by cachePackage
// or bundledPackage, without unpacking it anywhere.
func manifestOf(cp CachedPackage) (*PackageJSON, func(string) bool, error) {
	if cp.Dir != "" {
		pj, _, err := readManifest(cp.Dir)
		return pj, hasFileIn(cp.Dir), err
	}
	r, err := OpenTarball(cp.TarballPath)
	if err != nil {
		return nil, nil, err
	}
	if cp.Subdir != "" {
		r = r.sub(cp.Subdir)
	}
	pj, err := r.ReadPackageJSON()
	return pj, r.has, err
}

// checkTrusted fails, before anything is unpacked or run, on each dependency
// outside trustedDependencies that has an install script.
//
// Which packages have one is read from the lock where the lock says it: a v2 or
// v3 lock's hasInstallScript. The script itself is then named from the package's
// manifest, read from the cached tarball (downloading it if need be) and never
// unpacked. A v1 lock records no such flag, so every untrusted package's manifest
// is read. A local package (a link, a directory, a tarball on disk) is read where
// it is in every lock version: that costs nothing, and npm runs a link's prepare
// as well, which the flag does not cover.
//
// A package that only an off-platform optional entry carries is left out: npm
// would not install it, and its scripts are not run (see runEvent).
func checkTrusted(c *client, ca *cache, work []Package, trusted trustSet, lockFlags bool, opts Options) error {
	root := filepath.Dir(opts.LockfilePath)
	var (
		mu     sync.Mutex
		found  []untrustedScript
		wg     sync.WaitGroup
		sem    = make(chan struct{}, opts.Concurrency)
		byPath = make(map[string]Package, len(work))
	)
	for _, p := range work {
		byPath[p.Path] = p
	}

	inspect := func(p Package) {
		var cp CachedPackage
		var err error
		if p.InBundle {
			parent, ok := byPath[p.BundledIn]
			if !ok {
				err = fmt.Errorf("bundled package has no parent to come from")
			} else {
				var pcp CachedPackage
				if pcp, _, err = cachePackage(c, ca, parent, root); err == nil {
					cp, err = bundledPackage(p, map[string]CachedPackage{parent.Path: pcp})
				}
			}
		} else {
			cp, _, err = cachePackage(c, ca, p, root)
		}
		var pj *PackageJSON
		var has func(string) bool
		if err == nil {
			pj, has, err = manifestOf(cp)
		}
		u := untrustedScript{path: p.Path, name: trustName(p)}
		switch {
		case err != nil && p.HasInstallScript:
			// The lock says there is one; failing to read which is no reason to
			// let it through.
			u.event = "an install script (hasInstallScript in the lock)"
		case err != nil:
			// The install itself reports a package it cannot get.
			return
		default:
			u.event, u.script = unrunScript(pj, has, false)
			if u.event == "" && p.Link {
				if s := pj.Scripts["prepare"]; s != "" {
					u.event, u.script = "prepare", s
				}
			}
			if u.event == "" {
				return
			}
		}
		mu.Lock()
		found = append(found, u)
		mu.Unlock()
	}

	for _, p := range work {
		if trusted.has(p) || (p.Optional && !platformMatches(p)) {
			continue
		}
		// A local package is on disk already, and read whatever the lock says.
		if lockFlags && !p.HasInstallScript && !isLocal(p) {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(p Package) {
			defer wg.Done()
			defer func() { <-sem }()
			inspect(p)
		}(p)
	}
	wg.Wait()
	if len(found) > 0 {
		return untrustedError(found, "")
	}
	return nil
}
