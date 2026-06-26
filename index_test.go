package npmgo

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// pkgRegistry serves a set of named package tarballs and reports a lockfile
// referencing them. The name maps to URL path /<name>.tgz.
func pkgRegistry(t *testing.T, pkgs map[string]map[string]string) (*httptest.Server, map[string][]byte) {
	t.Helper()
	tarballs := make(map[string][]byte, len(pkgs))
	for name, files := range pkgs {
		entries := make([]tarEntry, 0, len(files))
		for n, b := range files {
			entries = append(entries, tarEntry{name: n, body: b})
		}
		tarballs[name] = makeTarball(t, entries)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Path[1 : len(r.URL.Path)-len(".tgz")] // strip leading "/" and ".tgz"
		if body, ok := tarballs[key]; ok {
			w.Write(body)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return srv, tarballs
}

func reactishLock(srvURL string, tb map[string][]byte) string {
	entry := func(path, urlkey, version string) string {
		return fmt.Sprintf(`"node_modules/%s": {"version":"%s","resolved":"%s/%s.tgz","integrity":"%s"}`,
			path, version, srvURL, urlkey, sri(tb[urlkey]))
	}
	return fmt.Sprintf(`{
		"lockfileVersion": 3,
		"packages": {
			"": {"name":"app"},
			%s,
			%s,
			%s,
			%s
		}
	}`,
		entry("react", "react", "18.3.1"),
		entry("react-dom", "react-dom", "18.3.1"),
		entry("@scope/util", "util", "2.0.0"),
		entry("noext", "noext", "1.0.0"),
	)
}

func cacheTheReactish(t *testing.T) (*PackageIndex, string) {
	t.Helper()
	srv, tb := pkgRegistry(t, map[string]map[string]string{
		"react": {
			"package.json": `{"name":"react","version":"18.3.1","main":"index.js","exports":{".":{"default":"./index.js"},"./jsx-runtime":"./jsx-runtime.js"}}`,
			"index.js":     "module.exports = {createElement:1}",
			"jsx-runtime.js": "module.exports = {jsx:1}",
		},
		"react-dom": {
			"package.json": `{"name":"react-dom","version":"18.3.1","main":"index.js","exports":{".":"./index.js","./client":"./client.js"}}`,
			"index.js":     "var React = require('react'); module.exports = {render:1}",
			"client.js":    "var React = require('react'); var d = require('./index.js'); module.exports = {createRoot:1}",
		},
		"util": {
			"package.json": `{"name":"@scope/util","version":"2.0.0","main":"lib/main.js"}`,
			"lib/main.js":  "module.exports = 42",
		},
		"noext": {
			"package.json": `{"name":"noext","version":"1.0.0","main":"lib/entry"}`,
			"lib/entry.js": "module.exports = 'noext'",
		},
	})
	dir := t.TempDir()
	lockPath := writeLockfile(t, dir, reactishLock(srv.URL, tb))

	idx, err := CachePackages(Options{
		LockfilePath: lockPath,
		Registry:     srv.URL,
		CacheDir:     filepath.Join(dir, "cache"),
	})
	if err != nil {
		t.Fatalf("CachePackages: %v", err)
	}
	return idx, dir
}

func TestCachePackagesIndexNoNodeModules(t *testing.T) {
	idx, dir := cacheTheReactish(t)

	for _, name := range []string{"react", "react-dom", "@scope/util", "noext"} {
		cp, ok := idx.Packages[name]
		if !ok {
			t.Errorf("index missing %s", name)
			continue
		}
		if _, err := os.Stat(cp.TarballPath); err != nil {
			t.Errorf("%s tarball not in cache: %v", name, err)
		}
		if cp.Name != name {
			t.Errorf("CachedPackage.Name = %q, want %q", cp.Name, name)
		}
	}
	if idx.Packages["react"].Version != "18.3.1" {
		t.Errorf("react version = %q", idx.Packages["react"].Version)
	}

	// CacheOnly must never create a node_modules directory.
	if _, err := os.Stat(filepath.Join(dir, "node_modules")); !os.IsNotExist(err) {
		t.Errorf("node_modules should not exist, stat err=%v", err)
	}
}

func TestResolveImportBareAndSubpath(t *testing.T) {
	idx, _ := cacheTheReactish(t)

	cases := []struct {
		spec, wantPkg, wantFile string
	}{
		{"react", "react", "index.js"},                  // exports "." -> default
		{"react/jsx-runtime", "react", "jsx-runtime.js"}, // subpath via exports
		{"react-dom", "react-dom", "index.js"},           // exports "." string
		{"react-dom/client", "react-dom", "client.js"},   // subpath
		{"@scope/util", "@scope/util", "lib/main.js"},    // scoped + main
		{"noext", "noext", "lib/entry.js"},               // extension fallback
	}
	for _, c := range cases {
		pkg, file, ok := idx.ResolveImport(c.spec, "", "")
		if !ok || pkg != c.wantPkg || file != c.wantFile {
			t.Errorf("ResolveImport(%q) = (%q,%q,%v), want (%q,%q,true)",
				c.spec, pkg, file, ok, c.wantPkg, c.wantFile)
		}
	}

	if _, _, ok := idx.ResolveImport("does-not-exist", "", ""); ok {
		t.Error("unknown package should not resolve")
	}
}

func TestResolveImportRelativeWithinPackage(t *testing.T) {
	idx, _ := cacheTheReactish(t)

	// react-dom/client.js imports './index.js' -> resolve within react-dom.
	pkg, file, ok := idx.ResolveImport("./index.js", "react-dom", ".")
	if !ok || pkg != "react-dom" || file != "index.js" {
		t.Errorf("relative ./index.js = (%q,%q,%v)", pkg, file, ok)
	}
	// Relative import with no importer package cannot resolve.
	if _, _, ok := idx.ResolveImport("./x", "", ""); ok {
		t.Error("relative import without importer should fail")
	}
}
