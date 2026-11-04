package npmgo

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// deadRegistry refuses connections, so a local dependency that fell through to
// the registry fails the test instead of passing by accident.
const deadRegistry = "http://127.0.0.1:1"

// localProject is a clean project: a lock file, a vendored tarball and a
// directory dependency, with no node_modules and an empty cache.
type localProject struct {
	root, cache string
	tarball     []byte
}

func (lp localProject) lock() string   { return filepath.Join(lp.root, "package-lock.json") }
func (lp localProject) target() string { return filepath.Join(lp.root, "node_modules") }

func (lp localProject) options() Options {
	return Options{LockfilePath: lp.lock(), TargetDir: lp.target(), CacheDir: lp.cache, Registry: deadRegistry}
}

func (lp localProject) writeLock(t *testing.T, packages string) {
	t.Helper()
	body := fmt.Sprintf(`{"lockfileVersion":3,"packages":{"":{"name":"app"},%s}}`, packages)
	if err := os.WriteFile(lp.lock(), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeAt(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newLocalProject(t *testing.T) localProject {
	t.Helper()
	dir := t.TempDir()
	lp := localProject{root: filepath.Join(dir, "app"), cache: filepath.Join(dir, "cache")}
	lp.tarball = makeTarball(t, []tarEntry{
		{name: "package.json", body: `{"name":"@acme/core","version":"1.2.0","main":"index.js"}`},
		{name: "index.js", body: "module.exports = 'core'"},
	})
	writeAt(t, filepath.Join(lp.root, "vendor", "core-1.2.0.tgz"), string(lp.tarball))
	writeAt(t, filepath.Join(lp.root, "libs", "dirdep", "package.json"), `{"name":"dirdep","version":"2.0.0","main":"index.js"}`)
	writeAt(t, filepath.Join(lp.root, "libs", "dirdep", "index.js"), "module.exports = 'dir'")
	writeAt(t, filepath.Join(lp.root, "libs", "dirdep", "node_modules", "junk", "index.js"), "junk")
	return lp
}

// bothKinds is npm's default lock for a file: tarball and a file: directory.
func (lp localProject) bothKinds() string {
	return fmt.Sprintf(`
		"node_modules/@acme/core": {"version":"1.2.0","resolved":"file:vendor/core-1.2.0.tgz","integrity":%q},
		"node_modules/dirdep": {"resolved":"libs/dirdep","link":true},
		"libs/dirdep": {"version":"2.0.0"}`, sri(lp.tarball))
}

func TestInstallLocalTarballAndDirectory(t *testing.T) {
	lp := newLocalProject(t)
	lp.writeLock(t, lp.bothKinds())
	if err := Install(lp.options()); err != nil {
		t.Fatalf("Install: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(lp.target(), "@acme", "core", "index.js"))
	if err != nil || string(got) != "module.exports = 'core'" {
		t.Errorf("tarball not extracted: %q, %v", got, err)
	}

	link := filepath.Join(lp.target(), "dirdep")
	dest, err := os.Readlink(link)
	if err != nil {
		t.Fatalf("directory dependency is not a symlink: %v", err)
	}
	if want := filepath.Join("..", "libs", "dirdep"); dest != want {
		t.Errorf("link = %q, want %q", dest, want)
	}
	if got, err := os.ReadFile(filepath.Join(link, "index.js")); err != nil || string(got) != "module.exports = 'dir'" {
		t.Errorf("read through link: %q, %v", got, err)
	}

	// A second install changes nothing and does not fail.
	if err := Install(lp.options()); err != nil {
		t.Fatalf("second Install: %v", err)
	}
}

// A file: directory without "link" is npm's install-links=true form, which npm
// installs as a copy.
func TestInstallLocalDirectoryCopy(t *testing.T) {
	lp := newLocalProject(t)
	lp.writeLock(t, `"node_modules/dirdep": {"version":"2.0.0","resolved":"file:libs/dirdep"}`)
	if err := Install(lp.options()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	target := filepath.Join(lp.target(), "dirdep")
	if info, err := os.Lstat(target); err != nil || !info.IsDir() {
		t.Fatalf("want a real directory: %v, %v", info, err)
	}
	if _, err := os.Stat(filepath.Join(target, "index.js")); err != nil {
		t.Errorf("index.js not copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "node_modules")); err == nil {
		t.Error("the source's node_modules was copied")
	}
}

// A linked directory's own dependencies are recorded under it and must land
// there, where Node looks for them from the link's real path.
func TestInstallLinkedDirectoryDependency(t *testing.T) {
	lp := newLocalProject(t)
	// As every local path in the lock, this one is relative to the lock file.
	lp.writeLock(t, `
		"node_modules/dirdep": {"resolved":"libs/dirdep","link":true},
		"libs/dirdep": {"version":"2.0.0"},
		"libs/dirdep/node_modules/@acme/core": {"version":"1.2.0","resolved":"file:vendor/core-1.2.0.tgz"}`)
	if err := Install(lp.options()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if _, err := os.Stat(filepath.Join(lp.root, "libs", "dirdep", "node_modules", "@acme", "core", "index.js")); err != nil {
		t.Errorf("dependency of the linked directory: %v", err)
	}
}

// node_modules left by an earlier install must not hide a broken entry: this is
// how the defect stayed unnoticed in Shoka.
func TestInstallLocalLeftoverDoesNotHideFailure(t *testing.T) {
	lp := newLocalProject(t)
	lp.writeLock(t, lp.bothKinds())
	if err := Install(lp.options()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := os.Remove(filepath.Join(lp.root, "vendor", "core-1.2.0.tgz")); err != nil {
		t.Fatal(err)
	}
	err := Install(lp.options())
	if err == nil || !strings.Contains(err.Error(), "node_modules/@acme/core") {
		t.Fatalf("err = %v, want a failure naming node_modules/@acme/core", err)
	}
}

// A vendored tarball rebuilt under the same version must replace the old files.
func TestInstallLocalTarballRebuiltSameVersion(t *testing.T) {
	lp := newLocalProject(t)
	lp.writeLock(t, lp.bothKinds())
	if err := Install(lp.options()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	rebuilt := makeTarball(t, []tarEntry{
		{name: "package.json", body: `{"name":"@acme/core","version":"1.2.0","main":"index.js"}`},
		{name: "index.js", body: "module.exports = 'rebuilt'"},
	})
	writeAt(t, filepath.Join(lp.root, "vendor", "core-1.2.0.tgz"), string(rebuilt))
	lp.writeLock(t, `"node_modules/@acme/core": {"version":"1.2.0","resolved":"file:vendor/core-1.2.0.tgz"}`)
	if err := Install(lp.options()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(lp.target(), "@acme", "core", "index.js"))
	if string(got) != "module.exports = 'rebuilt'" {
		t.Errorf("index.js = %q, stale", got)
	}
}

// Replacing a link with a tarball must not write through it into the source.
func TestInstallLocalTarballReplacesLink(t *testing.T) {
	lp := newLocalProject(t)
	lp.writeLock(t, `"node_modules/dirdep": {"resolved":"libs/dirdep","link":true}, "libs/dirdep": {"version":"2.0.0"}`)
	if err := Install(lp.options()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	lp.writeLock(t, `"node_modules/dirdep": {"version":"1.2.0","resolved":"file:vendor/core-1.2.0.tgz"}`)
	if err := Install(lp.options()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(lp.root, "libs", "dirdep", "index.js"))
	if string(got) != "module.exports = 'dir'" {
		t.Errorf("the linked source was overwritten: %q", got)
	}
}

func TestCachePackagesLocalTarballAndDirectory(t *testing.T) {
	lp := newLocalProject(t)
	lp.writeLock(t, lp.bothKinds())
	idx, err := CachePackages(lp.options())
	if err != nil {
		t.Fatalf("CachePackages: %v", err)
	}
	if _, err := os.Stat(lp.target()); err == nil {
		t.Error("CachePackages created node_modules")
	}

	cp := idx.Packages["@acme/core"]
	if !strings.HasPrefix(cp.TarballPath, lp.cache) {
		t.Errorf("tarball not in the cache: %+v", cp)
	}
	if got := idx.Packages["dirdep"]; got.Version != "2.0.0" || got.Dir == "" {
		t.Errorf("dirdep = %+v", got)
	}

	for _, spec := range []string{"@acme/core", "dirdep"} {
		pkg, file, ok := idx.ResolveImport(spec, "", "")
		if !ok || file != "index.js" {
			t.Fatalf("ResolveImport(%s) = (%q,%q,%v)", spec, pkg, file, ok)
		}
		r, err := idx.Reader(pkg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.ReadFile(file); err != nil {
			t.Errorf("%s: %v", spec, err)
		}
	}

	r, _ := idx.Reader("dirdep")
	for _, name := range r.List() {
		if strings.Contains(name, "node_modules") {
			t.Errorf("reader lists %s", name)
		}
	}
}

// With no integrity in the lock there is nothing to verify, and no reason to ask
// the registry; the cache key comes from the bytes.
func TestCachePackagesLocalTarballWithoutIntegrity(t *testing.T) {
	lp := newLocalProject(t)
	lp.writeLock(t, `"node_modules/@acme/core": {"version":"1.2.0","resolved":"file:vendor/core-1.2.0.tgz"}`)
	idx, err := CachePackages(lp.options())
	if err != nil {
		t.Fatalf("CachePackages: %v", err)
	}
	if got := idx.Packages["@acme/core"].Integrity; got != sri(lp.tarball) {
		t.Errorf("integrity = %q, want %q", got, sri(lp.tarball))
	}
}

// The v1 lock records a local source in "version", with no "resolved".
func TestLegacyLockLocalDependencies(t *testing.T) {
	lp := newLocalProject(t)
	body := fmt.Sprintf(`{"lockfileVersion":1,"dependencies":{
		"@acme/core":{"version":"file:vendor/core-1.2.0.tgz","integrity":%q},
		"dirdep":{"version":"file:libs/dirdep"},
		"inner":{"version":"1.0.0","bundled":true}}}`, sri(lp.tarball))
	if err := os.WriteFile(lp.lock(), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	pkgs, err := ParseLockfileFile(lp.lock())
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 2 {
		t.Fatalf("got %+v, want the two local packages and not the bundled one", pkgs)
	}
	if err := Install(lp.options()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if _, err := os.Stat(filepath.Join(lp.target(), "@acme", "core", "index.js")); err != nil {
		t.Error(err)
	}
	if _, err := os.Readlink(filepath.Join(lp.target(), "dirdep")); err != nil {
		t.Errorf("v1 directory should be linked: %v", err)
	}
}

func TestParseLockfileLinkTakesTargetFields(t *testing.T) {
	pkgs, err := ParseLockfile([]byte(`{"lockfileVersion":3,"packages":{
		"node_modules/d": {"resolved":"libs/d","link":true},
		"libs/d": {"version":"3.0.0","dev":true,"dependencies":{"x":"1"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 1 || pkgs[0].Version != "3.0.0" || !pkgs[0].Dev || pkgs[0].Dependencies["x"] != "1" {
		t.Errorf("got %+v", pkgs)
	}
}

// Each broken entry fails by name in both modes.
func TestLocalFailuresNameTheEntry(t *testing.T) {
	cases := []struct {
		name, lock, entry, reason string
	}{
		{
			name:   "missing tarball",
			lock:   `"node_modules/gone": {"version":"1.0.0","resolved":"file:vendor/gone.tgz"}`,
			entry:  "node_modules/gone",
			reason: "no such file",
		},
		{
			name:   "missing directory",
			lock:   `"node_modules/gone": {"resolved":"libs/gone","link":true}`,
			entry:  "node_modules/gone",
			reason: "no such file",
		},
		{
			name:   "integrity mismatch",
			lock:   `"node_modules/@acme/core": {"version":"1.2.0","resolved":"file:vendor/core-1.2.0.tgz","integrity":"sha512-AAAA"}`,
			entry:  "node_modules/@acme/core",
			reason: "integrity mismatch",
		},
		{
			name:   "directory without package.json",
			lock:   `"node_modules/empty": {"resolved":"vendor","link":true}`,
			entry:  "node_modules/empty",
			reason: "not a package",
		},
		{
			name:   "link without a path",
			lock:   `"node_modules/nowhere": {"link":true}`,
			entry:  "node_modules/nowhere",
			reason: "no path",
		},
		{
			name:   "no source at all",
			lock:   `"node_modules/bare": {}`,
			entry:  "node_modules/bare",
			reason: "",
		},
	}
	for _, tc := range cases {
		modes := map[string]func(Options) error{
			"Install":       Install,
			"CachePackages": func(o Options) error { _, err := CachePackages(o); return err },
		}
		for mode, run := range modes {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				lp := newLocalProject(t)
				lp.writeLock(t, tc.lock)
				err := run(lp.options())
				if err == nil {
					t.Fatal("no error")
				}
				if !strings.Contains(err.Error(), tc.entry) || !strings.Contains(err.Error(), tc.reason) {
					t.Errorf("err = %v, want it to name %q and say %q", err, tc.entry, tc.reason)
				}
			})
		}
	}
}

func TestCachePackagesLocalFileThatIsNoTarball(t *testing.T) {
	lp := newLocalProject(t)
	writeAt(t, filepath.Join(lp.root, "vendor", "bad.tgz"), "not a tarball")
	lp.writeLock(t, `"node_modules/bad": {"version":"1.0.0","resolved":"file:vendor/bad.tgz"}`)
	if _, err := CachePackages(lp.options()); err == nil || !strings.Contains(err.Error(), "node_modules/bad") {
		t.Fatalf("err = %v, want a failure naming node_modules/bad", err)
	}
}

func TestInstallGitDependencyFailsByName(t *testing.T) {
	lp := newLocalProject(t)
	lp.writeLock(t, `"node_modules/g": {"version":"1.0.0","resolved":"git+ssh://git@github.com/o/r.git#abc"}`)
	err := Install(lp.options())
	if err == nil || !strings.Contains(err.Error(), "node_modules/g") || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("err = %v, want a failure naming node_modules/g", err)
	}
}

// A lock path that climbs out of node_modules must not reach the removal that
// replacing a link does.
func TestInstallLinkRejectsUnsafePath(t *testing.T) {
	lp := newLocalProject(t)
	keep := filepath.Join(lp.root, "keep", "file")
	writeAt(t, keep, "x")
	lp.writeLock(t, `"node_modules/../keep": {"resolved":"libs/dirdep","link":true}`)
	if err := Install(lp.options()); err == nil {
		t.Fatal("no error")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("the path outside node_modules was removed: %v", err)
	}
}

// An optional dependency keeps its meaning: its failure is logged, not fatal.
func TestInstallOptionalLocalFailureTolerated(t *testing.T) {
	lp := newLocalProject(t)
	lp.writeLock(t, `"node_modules/gone": {"version":"1.0.0","resolved":"file:vendor/gone.tgz","optional":true}`)
	var logged []string
	opts := lp.options()
	opts.Logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	if err := Install(opts); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if !strings.Contains(strings.Join(logged, "\n"), "gone@1.0.0 skipped (optional)") {
		t.Errorf("not logged: %q", logged)
	}
}

func TestInstallProductionSkipsDevLink(t *testing.T) {
	lp := newLocalProject(t)
	lp.writeLock(t, `"node_modules/dirdep": {"resolved":"libs/dirdep","link":true}, "libs/dirdep": {"version":"2.0.0","dev":true}`)
	opts := lp.options()
	opts.Production = true
	if err := Install(opts); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(lp.target(), "dirdep")); err == nil {
		t.Error("dev link installed under Production")
	}
}
