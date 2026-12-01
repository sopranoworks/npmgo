package npmgo

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
)

// Package is a single resolved dependency that must be downloaded and
// extracted. Path is the install location relative to the project root,
// e.g. "node_modules/react" or "node_modules/a/node_modules/b".
type Package struct {
	Path         string            // install path, e.g. "node_modules/react"
	Name         string            // published registry name; differs from the install path basename for npm aliases (install "string-width-cjs" -> published "string-width"). Empty when it matches.
	Version      string            // resolved version
	Resolved     string            // tarball URL, git URL, or local path (see Link)
	Integrity    string            // subresource integrity, e.g. "sha512-..."
	Dependencies map[string]string // declared dependencies (informational)
	Dev          bool              // development-only dependency
	Optional     bool              // optional dependency (failure is non-fatal)
	Link         bool              // Resolved is a local path that npm links: a directory is symlinked rather than copied
	InBundle     bool              // shipped inside a parent package's tarball; never fetched
	BundledIn    string            // lock path of the parent whose tarball holds an InBundle package; empty if the lock has none
	Peer         bool              // peer dependency, as exposed to scripts
	DevOptional  bool              // reached through both dev and optional paths, as exposed to scripts
	OS           []string          // platforms the package supports, from the lock
	CPU          []string          // architectures the package supports, from the lock

	// HasInstallScript is a v2/v3 lock's hasInstallScript: the package has a
	// preinstall, install or postinstall script, or a binding.gyp that npm builds.
	// A v1 lock does not record it, and it is always false there.
	HasInstallScript bool
}

// rawLockfile mirrors the on-disk package-lock.json structure for
// lockfileVersion 1, 2 and 3.
type rawLockfile struct {
	LockfileVersion int                       `json:"lockfileVersion"`
	Packages        map[string]rawLockPackage `json:"packages"`
	Dependencies    map[string]rawLockDep     `json:"dependencies"`
}

// rawLockPackage is an entry in the v2/v3 "packages" map. The map key is
// the install path ("" for the root project).
type rawLockPackage struct {
	Name                 string            `json:"name"`
	Version              string            `json:"version"`
	Resolved             string            `json:"resolved"`
	Integrity            string            `json:"integrity"`
	Dependencies         map[string]string `json:"dependencies"`
	OptionalDependencies map[string]string `json:"optionalDependencies"`
	Dev                  bool              `json:"dev"`
	Optional             bool              `json:"optional"`
	Link                 bool              `json:"link"`
	InBundle             bool              `json:"inBundle"`
	Peer                 bool              `json:"peer"`
	DevOptional          bool              `json:"devOptional"`
	OS                   []string          `json:"os"`
	CPU                  []string          `json:"cpu"`
	HasInstallScript     bool              `json:"hasInstallScript"`
}

// rawLockDep is an entry in the legacy v1 "dependencies" tree.
type rawLockDep struct {
	Version      string                `json:"version"`
	Resolved     string                `json:"resolved"`
	Integrity    string                `json:"integrity"`
	Dev          bool                  `json:"dev"`
	Optional     bool                  `json:"optional"`
	Bundled      bool                  `json:"bundled"`
	Requires     map[string]string     `json:"requires"`
	Dependencies map[string]rawLockDep `json:"dependencies"`
}

// ParseLockfileFile reads and parses a package-lock.json from disk.
func ParseLockfileFile(path string) ([]Package, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read lockfile: %w", err)
	}
	return ParseLockfile(data)
}

// ParseLockfile parses package-lock.json bytes into the set of packages
// that must be installed. It supports lockfileVersion 1, 2 and 3.
//
// The v2/v3 "packages" map is preferred when present; otherwise the
// legacy v1 "dependencies" tree is walked. Every dependency is returned,
// whatever its source, for the install to satisfy or fail on by name. The only
// entries left out are those that install nothing of their own: the root
// project, and the source directories of the project and of its links (which
// are recorded outside node_modules).
func ParseLockfile(data []byte) ([]Package, error) {
	var lf rawLockfile
	if err := json.Unmarshal(data, &lf); err != nil {
		return nil, fmt.Errorf("parse lockfile: %w", err)
	}

	var pkgs []Package
	switch {
	case len(lf.Packages) > 0:
		for path, p := range lf.Packages {
			if path == "" {
				continue // the root project itself
			}
			// Only entries installed under a node_modules/ directory are
			// dependencies; workspace and link source dirs (e.g. "web",
			// "packages/foo") have a version but live in the repo and must
			// not be fetched.
			if !strings.Contains(path, "node_modules/") {
				continue
			}
			// A link entry records only where it points; its version and
			// flags are on the entry for that directory.
			if p.Link {
				t := lf.Packages[strings.TrimPrefix(p.Resolved, "file:")]
				p.Version = t.Version
				p.Dependencies = t.Dependencies
				p.OptionalDependencies = t.OptionalDependencies
				p.Dev = p.Dev || t.Dev
				p.Optional = p.Optional || t.Optional
				p.HasInstallScript = p.HasInstallScript || t.HasInstallScript
			}
			pkgs = append(pkgs, Package{
				Path:         path,
				Name:         p.Name,
				Version:      p.Version,
				Resolved:     p.Resolved,
				Integrity:    p.Integrity,
				Dependencies: mergeDeps(p.Dependencies, p.OptionalDependencies),
				Dev:          p.Dev,
				Optional:     p.Optional,
				Link:         p.Link,
				InBundle:     p.InBundle,
				Peer:         p.Peer,
				DevOptional:  p.DevOptional,
				OS:           p.OS,
				CPU:          p.CPU,

				HasInstallScript: p.HasInstallScript,
			})
		}
	case len(lf.Dependencies) > 0:
		collectLegacyDeps(lf.Dependencies, "", &pkgs)
	default:
		return nil, fmt.Errorf("lockfile contains no packages")
	}

	// Deterministic order makes installs and tests reproducible.
	sort.Slice(pkgs, func(i, j int) bool { return pkgs[i].Path < pkgs[j].Path })
	linkBundles(pkgs)
	return pkgs, nil
}

// lockRecordsScripts reports whether a lock records hasInstallScript, as a v2
// or v3 lock (one with a "packages" map, which ParseLockfile reads) does.
func lockRecordsScripts(data []byte) bool {
	var lf struct {
		Packages map[string]json.RawMessage `json:"packages"`
	}
	return json.Unmarshal(data, &lf) == nil && len(lf.Packages) > 0
}

// linkBundles records, for each bundled package, which package's tarball holds
// it: the nearest enclosing entry that is not bundled itself.
func linkBundles(pkgs []Package) {
	byPath := make(map[string]*Package, len(pkgs))
	for i := range pkgs {
		byPath[pkgs[i].Path] = &pkgs[i]
	}
	for i := range pkgs {
		if !pkgs[i].InBundle {
			continue
		}
		path := pkgs[i].Path
		for {
			cut := strings.LastIndex(path, "/node_modules/")
			if cut < 0 {
				break
			}
			path = path[:cut]
			if parent, ok := byPath[path]; ok && !parent.InBundle {
				pkgs[i].BundledIn = path
				break
			}
		}
	}
}

// collectLegacyDeps walks the recursive v1 "dependencies" tree, building
// the nested node_modules install paths. A v1 lock records a local or git
// source in "version" rather than "resolved", and npm links a local directory.
func collectLegacyDeps(deps map[string]rawLockDep, prefix string, out *[]Package) {
	for name, d := range deps {
		path := prefix + "node_modules/" + name
		resolved, version := d.Resolved, d.Version
		if resolved == "" && (isLocalRef(version) || isGitURL(version)) {
			resolved, version = version, ""
		}
		*out = append(*out, Package{
			Path:         path,
			Version:      version,
			Resolved:     resolved,
			Integrity:    d.Integrity,
			Dependencies: d.Requires,
			Dev:          d.Dev,
			Optional:     d.Optional,
			Link:         isLocalRef(resolved),
			InBundle:     d.Bundled,
		})
		if len(d.Dependencies) > 0 {
			collectLegacyDeps(d.Dependencies, path+"/", out)
		}
	}
}

// isLocalRef reports whether a resolved URL points at a local path
// (file:/link:) rather than a downloadable tarball.
func isLocalRef(resolved string) bool {
	return strings.HasPrefix(resolved, "file:") || strings.HasPrefix(resolved, "link:")
}

func mergeDeps(a, b map[string]string) map[string]string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	out := make(map[string]string, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}
