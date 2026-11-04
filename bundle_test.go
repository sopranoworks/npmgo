package npmgo

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// parentWithBundle is a parent tarball that ships "inner" in its own
// node_modules, the shape npm pack gives bundleDependencies.
func parentWithBundle(t *testing.T) []byte {
	t.Helper()
	return makeTarball(t, []tarEntry{
		{name: "package.json", body: `{"name":"parent","version":"1.0.0","main":"index.js"}`},
		{name: "index.js", body: "module.exports = require('inner')"},
		{name: "node_modules/inner/package.json", body: `{"name":"inner","version":"1.0.0","main":"index.js"}`},
		{name: "node_modules/inner/index.js", body: "module.exports = 'bundled'"},
		{name: "node_modules/inner/node_modules/deep/package.json", body: `{"name":"deep","version":"2.0.0","main":"d.js"}`},
		{name: "node_modules/inner/node_modules/deep/d.js", body: "module.exports = 'deep'"},
	})
}

// refusingRegistry fails every request and counts it, so a test can assert that
// nothing was asked of the registry at all.
func refusingRegistry(t *testing.T) (string, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &hits
}

func bundleProject(t *testing.T, tarball []byte) localProject {
	t.Helper()
	lp := newLocalProject(t)
	writeAt(t, filepath.Join(lp.root, "vendor", "parent-1.0.0.tgz"), string(tarball))
	lp.writeLock(t, fmt.Sprintf(`
		"node_modules/parent": {"version":"1.0.0","resolved":"file:vendor/parent-1.0.0.tgz","integrity":%q},
		"node_modules/parent/node_modules/inner": {"version":"1.0.0","inBundle":true},
		"node_modules/parent/node_modules/inner/node_modules/deep": {"version":"2.0.0","inBundle":true}`, sri(tarball)))
	return lp
}

func TestParseLockfileBundledIn(t *testing.T) {
	pkgs, err := ParseLockfile([]byte(`{"lockfileVersion":3,"packages":{
		"node_modules/parent": {"version":"1.0.0","resolved":"https://r/p.tgz"},
		"node_modules/parent/node_modules/a": {"version":"1.0.0","inBundle":true},
		"node_modules/parent/node_modules/a/node_modules/b": {"version":"1.0.0","inBundle":true}}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pkgs[1:] {
		if p.BundledIn != "node_modules/parent" {
			t.Errorf("%s bundled in %q, want the outermost parent", p.Path, p.BundledIn)
		}
	}
}

func TestInstallBundledComesFromParent(t *testing.T) {
	lp := bundleProject(t, parentWithBundle(t))
	url, hits := refusingRegistry(t)
	opts := lp.options()
	opts.Registry = url
	if err := Install(opts); err != nil {
		t.Fatalf("Install: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(lp.target(), "parent", "node_modules", "inner", "index.js"))
	if err != nil || string(got) != "module.exports = 'bundled'" {
		t.Errorf("inner = %q, %v", got, err)
	}
	if hits.Load() != 0 {
		t.Errorf("the registry was asked %d times", hits.Load())
	}
}

func TestCachePackagesBundledComesFromParent(t *testing.T) {
	lp := bundleProject(t, parentWithBundle(t))
	url, hits := refusingRegistry(t)
	opts := lp.options()
	opts.Registry = url
	idx, err := CachePackages(opts)
	if err != nil {
		t.Fatalf("CachePackages: %v", err)
	}
	if hits.Load() != 0 {
		t.Errorf("the registry was asked %d times", hits.Load())
	}
	for spec, want := range map[string]string{"inner": "module.exports = 'bundled'", "deep": "module.exports = 'deep'"} {
		pkg, file, ok := idx.ResolveImport(spec, "", "")
		if !ok {
			t.Fatalf("ResolveImport(%s) failed", spec)
		}
		r, err := idx.Reader(pkg)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := r.ReadFile(file); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v", spec, got, err)
		}
	}
}

// The bundle's code must be the one served even when the registry has a package
// of that name; before the fix the registry's was served, silently.
func TestCachePackagesBundledIgnoresRegistryOfSameName(t *testing.T) {
	impostor := makeTarball(t, []tarEntry{
		{name: "package.json", body: `{"name":"inner","version":"1.0.0","main":"index.js"}`},
		{name: "index.js", body: "module.exports = 'impostor'"},
	})
	srv, lookups := oneVersionRegistry(t, "inner", "1.0.0", impostor)
	lp := bundleProject(t, parentWithBundle(t))
	opts := lp.options()
	opts.Registry = srv.URL
	idx, err := CachePackages(opts)
	if err != nil {
		t.Fatalf("CachePackages: %v", err)
	}
	if lookups.Load() != 0 {
		t.Errorf("the registry was asked for inner %d times", lookups.Load())
	}
	r, err := idx.Reader("inner")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := r.ReadFile("index.js"); string(got) != "module.exports = 'bundled'" {
		t.Errorf("served %q", got)
	}
}

// The lock says bundled and the tarball disagrees: there is nowhere else to get
// it from, so it fails by name in both modes.
func TestBundledMissingFromParentFailsByName(t *testing.T) {
	tarball := makeTarball(t, []tarEntry{{name: "package.json", body: `{"name":"parent","version":"1.0.0"}`}})
	for mode, run := range map[string]func(Options) error{
		"Install":       Install,
		"CachePackages": func(o Options) error { _, err := CachePackages(o); return err },
	} {
		t.Run(mode, func(t *testing.T) {
			lp := bundleProject(t, tarball)
			err := run(lp.options())
			if err == nil || !strings.Contains(err.Error(), "node_modules/parent/node_modules/inner") {
				t.Fatalf("err = %v, want a failure naming the bundled entry", err)
			}
		})
	}
}

// A parent that lost its import name to another entry in deduplication must
// still be fetched, since the bundled package lives in it.
func TestCachePackagesBundleOfDedupedParent(t *testing.T) {
	tarball := parentWithBundle(t)
	lp := newLocalProject(t)
	writeAt(t, filepath.Join(lp.root, "vendor", "parent-1.0.0.tgz"), string(tarball))
	lp.writeLock(t, fmt.Sprintf(`
		"node_modules/parent": {"version":"9.0.0","resolved":"file:vendor/core-1.2.0.tgz"},
		"node_modules/x/node_modules/parent": {"version":"1.0.0","resolved":"file:vendor/parent-1.0.0.tgz","integrity":%q},
		"node_modules/x": {"version":"1.0.0","resolved":"file:vendor/core-1.2.0.tgz"},
		"node_modules/x/node_modules/parent/node_modules/inner": {"version":"1.0.0","inBundle":true}`, sri(tarball)))
	idx, err := CachePackages(lp.options())
	if err != nil {
		t.Fatalf("CachePackages: %v", err)
	}
	if _, _, ok := idx.ResolveImport("inner", "", ""); !ok {
		t.Error("inner not resolvable")
	}
	if got := idx.Packages["parent"].Version; got != "9.0.0" {
		t.Errorf("parent = %s, want the hoisted 9.0.0", got)
	}
}

func TestLegacyBundledComesFromParent(t *testing.T) {
	tarball := parentWithBundle(t)
	lp := newLocalProject(t)
	writeAt(t, filepath.Join(lp.root, "vendor", "parent-1.0.0.tgz"), string(tarball))
	body := fmt.Sprintf(`{"lockfileVersion":1,"dependencies":{"parent":{"version":"file:vendor/parent-1.0.0.tgz","integrity":%q,
		"dependencies":{"inner":{"version":"1.0.0","bundled":true}}}}}`, sri(tarball))
	if err := os.WriteFile(lp.lock(), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	idx, err := CachePackages(lp.options())
	if err != nil {
		t.Fatalf("CachePackages: %v", err)
	}
	if _, _, ok := idx.ResolveImport("inner", "", ""); !ok {
		t.Error("inner not resolvable")
	}
}
