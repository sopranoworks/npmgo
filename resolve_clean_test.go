package npmgo

import "testing"

// TestParseLockfileAliasAndResolveless covers the npm-workspaces shapes that
// previously caused packages to be silently dropped: an entry recorded with a
// version but no "resolved" URL, and an npm alias whose published name lives
// in the "name" field. Workspace source dirs (no node_modules/ in the path)
// must still be skipped.
func TestParseLockfileAliasAndResolveless(t *testing.T) {
	data := []byte(`{
      "lockfileVersion": 3,
      "packages": {
        "": {"name": "app", "workspaces": ["web"]},
        "web": {"name": "web", "version": "0.0.0"},
        "web/node_modules/mermaid": {"version": "11.15.0"},
        "web/node_modules/string-width-cjs": {"name": "string-width", "version": "4.2.3"}
      }
    }`)
	pkgs, err := ParseLockfile(data)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	byPath := make(map[string]Package, len(pkgs))
	for _, p := range pkgs {
		byPath[p.Path] = p
	}

	if _, ok := byPath["web"]; ok {
		t.Error("workspace source dir \"web\" should be skipped (no node_modules/ in path)")
	}

	mermaid, ok := byPath["web/node_modules/mermaid"]
	if !ok {
		t.Fatal("resolved-less workspace dependency mermaid was dropped")
	}
	if mermaid.Resolved != "" || mermaid.Version != "11.15.0" {
		t.Errorf("mermaid = %+v, want empty Resolved + version 11.15.0", mermaid)
	}

	alias, ok := byPath["web/node_modules/string-width-cjs"]
	if !ok {
		t.Fatal("alias entry string-width-cjs was dropped")
	}
	if alias.Name != "string-width" {
		t.Errorf("alias published name = %q, want string-width", alias.Name)
	}
}

// TestDedupePackagesPrefersResolved verifies that when an import name appears
// both as a directly-resolved entry and as a resolved-less duplicate, the
// resolved one is kept so no needless registry lookup is performed.
func TestDedupePackagesPrefersResolved(t *testing.T) {
	pkgs := []Package{
		{Path: "web/node_modules/foo", Version: "1.0.0"}, // resolved-less
		{Path: "node_modules/foo", Version: "1.0.0", Resolved: "https://r/foo.tgz"},
	}
	out := dedupePackages(pkgs)
	if len(out) != 1 {
		t.Fatalf("dedupePackages kept %d entries, want 1", len(out))
	}
	if out[0].Resolved == "" {
		t.Errorf("dedupePackages kept the resolved-less entry %+v", out[0])
	}
}

// TestResolveFileDirectoryRedirect covers a subpath that points at a directory
// whose own package.json redirects to the real file (e.g.
// "react-remove-scroll-bar/constants" -> "constants/package.json").
func TestResolveFileDirectoryRedirect(t *testing.T) {
	r, err := OpenTarball(writeTarball(t, map[string]string{
		"constants/package.json":   `{"main":"../dist/es5/constants.js","module":"../dist/es2015/constants.js"}`,
		"dist/es2015/constants.js": "export const X = 1",
		"dist/es5/constants.js":    "module.exports = {X:1}",
	}))
	if err != nil {
		t.Fatalf("open tarball: %v", err)
	}
	got, ok := resolveFile(r, "constants")
	// module (ESM) entry is preferred over main for bundling.
	if !ok || got != "dist/es2015/constants.js" {
		t.Errorf("resolveFile(constants) = (%q,%v), want (dist/es2015/constants.js,true)", got, ok)
	}
}

// TestResolveAsFileTypeScript covers packages that ship TypeScript source: an
// extensionless import must resolve to the .ts/.tsx file in the tarball.
func TestResolveAsFileTypeScript(t *testing.T) {
	r, err := OpenTarball(writeTarball(t, map[string]string{
		"src/Button.tsx": "export const Button = () => null",
		"src/util.ts":    "export const x = 1",
	}))
	if err != nil {
		t.Fatalf("open tarball: %v", err)
	}
	if got, ok := resolveFile(r, "src/Button"); !ok || got != "src/Button.tsx" {
		t.Errorf("resolveFile(src/Button) = (%q,%v), want (src/Button.tsx,true)", got, ok)
	}
	if got, ok := resolveFile(r, "src/util"); !ok || got != "src/util.ts" {
		t.Errorf("resolveFile(src/util) = (%q,%v), want (src/util.ts,true)", got, ok)
	}
}

// TestResolvePackageImportField covers Node "imports" ("#"-prefixed) specifiers,
// including condition selection: the browser-biased default must win over node.
func TestResolvePackageImportField(t *testing.T) {
	r, err := OpenTarball(writeTarball(t, map[string]string{
		"package.json":           `{"name":"vfile","imports":{"#minpath":{"node":"./lib/minpath.js","default":"./lib/minpath.browser.js"}}}`,
		"lib/minpath.js":         "node",
		"lib/minpath.browser.js": "browser",
	}))
	if err != nil {
		t.Fatalf("open tarball: %v", err)
	}
	idx := &PackageIndex{
		Packages: map[string]CachedPackage{"vfile": {Name: "vfile"}},
		readers:  map[string]*TarballReader{"vfile": r},
	}

	pkg, file, ok := idx.ResolvePackageImport("#minpath", "vfile")
	if !ok || pkg != "vfile" || file != "lib/minpath.browser.js" {
		t.Errorf("ResolvePackageImport(#minpath) = (%q,%q,%v), want (vfile,lib/minpath.browser.js,true)", pkg, file, ok)
	}

	if _, _, ok := idx.ResolvePackageImport("#nope", "vfile"); ok {
		t.Error("unknown # specifier should not resolve")
	}
	if _, _, ok := idx.ResolvePackageImport("#minpath", ""); ok {
		t.Error("# import with no importer package should not resolve")
	}
}
