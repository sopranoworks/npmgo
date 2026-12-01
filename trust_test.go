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

// tarballServer serves tarballs by path, as a registry's tarball URLs, and
// counts the requests.
type tarballServer struct {
	*httptest.Server
	files map[string][]byte
	hits  atomic.Int64
}

func newTarballServer(t *testing.T) *tarballServer {
	ts := &tarballServer{files: map[string][]byte{}}
	ts.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := ts.files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		ts.hits.Add(1)
		w.Write(data)
	}))
	t.Cleanup(ts.Close)
	return ts
}

// add serves a package's tarball and returns its URL and integrity.
func (ts *tarballServer) add(t *testing.T, name, manifest string) (url, integrity string) {
	t.Helper()
	body := fmt.Sprintf(`{"name":%q,"version":"1.0.0"%s}`, name, manifest)
	tarball := makeTarball(t, []tarEntry{{name: "package.json", body: body}})
	path := "/" + strings.ReplaceAll(name, "/", "-") + "-1.0.0.tgz"
	ts.files[path] = tarball
	return ts.URL + path, sri(tarball)
}

func installErr(t *testing.T, sp *scriptProject, mutate ...func(*Options)) (error, string) {
	t.Helper()
	sp.writeLock(t, strings.Join(sp.entries, ","))
	var logged lockedLog
	opts := sp.options()
	opts.Logf = logged.logf
	for _, m := range mutate {
		m(&opts)
	}
	return Install(opts), logged.text()
}

func TestTrustedDependencyScriptsRun(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/listed", "listed", `,"scripts":`+scriptsJSON("preinstall", "postinstall"), `,"hasInstallScript":true`)
	sp.add(t, "node_modules/plain", "plain", `,"scripts":{"test":"exit 1","build":"exit 1"}`, "")
	sp.trusting("listed")
	if err, log := installErr(t, sp); err != nil {
		t.Fatalf("Install: %v\n%s", err, log)
	}
	if got := sp.events(t); !equal(got, []string{"listed preinstall", "listed postinstall"}) {
		t.Errorf("ran %q", got)
	}
	if _, err := os.Stat(filepath.Join(sp.target(), "plain", "package.json")); err != nil {
		t.Error("the package with no install script was not installed:", err)
	}
}

// Every untrusted package with a script is named, with its script, in one error,
// and nothing is unpacked or run first: not even the project's preinstall.
func TestUntrustedFailsBeforeUnpacking(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/aaa", "aaa", `,"scripts":{"postinstall":"node fetch.js"}`, `,"hasInstallScript":true`)
	sp.add(t, "node_modules/@s/native", "@s/native", "", `,"hasInstallScript":true`, tarEntry{name: "binding.gyp", body: "{}"})
	sp.add(t, "node_modules/ok", "ok", `,"scripts":`+scriptsJSON("postinstall"), `,"hasInstallScript":true`)
	sp.add(t, "node_modules/plain", "plain", "", "")
	writeAt(t, filepath.Join(sp.root, "libs", "lnk", "package.json"), `{"name":"lnk","version":"1.0.0","scripts":{"prepare":"tsc"}}`)
	sp.addRaw(`"node_modules/lnk": {"resolved":"libs/lnk","link":true}, "libs/lnk": {"version":"1.0.0"}`)
	writeAt(t, filepath.Join(sp.root, "package.json"), `{"name":"app","scripts":`+scriptsJSON("preinstall")+`}`)
	sp.trusting("ok")

	err, _ := installErr(t, sp)
	if err == nil {
		t.Fatal("no error")
	}
	t.Logf("error:\n%v", err)
	for _, want := range []string{
		`aaa (node_modules/aaa): postinstall script "node fetch.js"`,
		`@s/native (node_modules/@s/native): install script "node-gyp rebuild"`,
		`lnk (node_modules/lnk): prepare script "tsc"`,
		"3 dependencies", "trustedDependencies", "--ignore-scripts", "Options.IgnoreScripts",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q", want)
		}
	}
	for _, not := range []string{"node_modules/ok", "node_modules/plain"} {
		if strings.Contains(err.Error(), not) {
			t.Errorf("error names %s", not)
		}
	}
	if _, err := os.Stat(sp.target()); !os.IsNotExist(err) {
		t.Errorf("node_modules exists: %v", err)
	}
	if got := sp.events(t); got != nil {
		t.Errorf("ran %q", got)
	}
}

// The project's own scripts are not a dependency's: they run with nothing trusted.
func TestRootScriptsRunWithEmptyList(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/plain", "plain", "", "")
	writeAt(t, filepath.Join(sp.root, "package.json"), `{"name":"app","scripts":`+scriptsJSON("preinstall", "postinstall", "prepare")+`}`)
	sp.trusting()
	if err, log := installErr(t, sp); err != nil {
		t.Fatalf("Install: %v\n%s", err, log)
	}
	if got := sp.events(t); !equal(got, []string{"app preinstall", "app postinstall", "app prepare"}) {
		t.Errorf("ran %q", got)
	}
}

// No package.json at all trusts nothing, and still installs what has no script.
func TestNoPackageJSONTrustsNothing(t *testing.T) {
	lp := newLocalProject(t)
	lp.writeLock(t, lp.bothKinds())
	if err := Install(lp.options()); err != nil {
		t.Fatalf("Install: %v", err)
	}
}

func TestIgnoreScriptsWithUntrusted(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/aaa", "aaa", `,"bin":"cli.js","scripts":`+scriptsJSON("postinstall"), `,"hasInstallScript":true`,
		tarEntry{name: "cli.js", body: "x"})
	sp.trusting()
	err, log := installErr(t, sp, func(o *Options) { o.IgnoreScripts = true })
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if !strings.Contains(log, "aaa@1.0.0: postinstall script not run (ignore-scripts)") {
		t.Errorf("log:\n%s", log)
	}
	if got := sp.events(t); got != nil {
		t.Errorf("ran %q", got)
	}
	if _, err := os.Lstat(filepath.Join(sp.target(), ".bin", "aaa")); err != nil {
		t.Error("bin not linked:", err)
	}
}

func TestStaleTrustedNameReported(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/listed", "listed", `,"scripts":`+scriptsJSON("postinstall"), `,"hasInstallScript":true`)
	sp.trusting("listed", "gone-package")
	err, log := installErr(t, sp)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if !strings.Contains(log, `trustedDependencies: "gone-package" matches no package in the lock file`) {
		t.Errorf("log:\n%s", log)
	}
	if strings.Contains(log, `"listed" matches no package`) {
		t.Error("a listed package that is there was called stale")
	}
}

func TestTrustedDependenciesMalformed(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/plain", "plain", "", "")
	sp.writeLock(t, strings.Join(sp.entries, ","))
	writeAt(t, filepath.Join(sp.root, "package.json"), `{"name":"app","trustedDependencies":"plain"}`)
	if err := Install(sp.options()); err == nil || !strings.Contains(err.Error(), "trustedDependencies must be an array") {
		t.Fatalf("err = %v", err)
	}
}

// A registry package the lock flags is fetched to name its script, but never
// unpacked; one it does not flag is not fetched before the install.
func TestUntrustedRegistryPackageV3(t *testing.T) {
	sp := newScriptProject(t)
	ts := newTarballServer(t)
	url, sum := ts.add(t, "flagged", `,"scripts":{"install":"node build.js"}`)
	sp.addRaw(fmt.Sprintf(`"node_modules/flagged": {"version":"1.0.0","resolved":%q,"integrity":%q,"hasInstallScript":true}`, url, sum))
	url, sum = ts.add(t, "quiet", "")
	sp.addRaw(fmt.Sprintf(`"node_modules/quiet": {"version":"1.0.0","resolved":%q,"integrity":%q}`, url, sum))
	sp.trusting()

	err, _ := installErr(t, sp)
	if err == nil || !strings.Contains(err.Error(), `flagged (node_modules/flagged): install script "node build.js"`) {
		t.Fatalf("err = %v", err)
	}
	if n := ts.hits.Load(); n != 1 {
		t.Errorf("%d fetches, want 1 (only the flagged package)", n)
	}
	if _, err := os.Stat(sp.target()); !os.IsNotExist(err) {
		t.Errorf("node_modules exists: %v", err)
	}
}

// A v3 lock that does not flag a script a registry package has is caught on the
// unpacked package, before any script runs. (A local package is read before
// unpacking whatever the lock says.)
func TestUnflaggedScriptCaughtAfterUnpacking(t *testing.T) {
	sp := newScriptProject(t)
	ts := newTarballServer(t)
	url, sum := ts.add(t, "sneaky", `,"scripts":`+scriptsJSON("postinstall"))
	sp.addRaw(fmt.Sprintf(`"node_modules/sneaky": {"version":"1.0.0","resolved":%q,"integrity":%q}`, url, sum))
	writeAt(t, filepath.Join(sp.root, "package.json"), `{"name":"app","scripts":`+scriptsJSON("postinstall")+`}`)
	sp.trusting()
	err, _ := installErr(t, sp)
	if err == nil || !strings.Contains(err.Error(), "sneaky (node_modules/sneaky): postinstall") ||
		!strings.Contains(err.Error(), "the lock file did not record them") {
		t.Fatalf("err = %v", err)
	}
	if got := sp.events(t); got != nil {
		t.Errorf("ran %q", got)
	}
}

// A v1 lock records no hasInstallScript: every untrusted package's manifest is
// read, from the cache or the registry, before anything is unpacked.
func TestUntrustedV1Lock(t *testing.T) {
	sp := newScriptProject(t)
	ts := newTarballServer(t)
	hookURL, hookSum := ts.add(t, "hook", `,"scripts":{"preinstall":"node pre.js"}`)
	plainURL, plainSum := ts.add(t, "plain", "")
	okURL, okSum := ts.add(t, "ok", `,"scripts":`+scriptsJSON("postinstall"))
	lock := fmt.Sprintf(`{"lockfileVersion":1,"dependencies":{
		"hook":{"version":"1.0.0","resolved":%q,"integrity":%q},
		"plain":{"version":"1.0.0","resolved":%q,"integrity":%q},
		"ok":{"version":"1.0.0","resolved":%q,"integrity":%q}}}`, hookURL, hookSum, plainURL, plainSum, okURL, okSum)
	writeAt(t, sp.lock(), lock)
	writeAt(t, filepath.Join(sp.root, "package.json"), `{"name":"app","trustedDependencies":["ok"]}`)

	err := Install(sp.options())
	if err == nil || !strings.Contains(err.Error(), `hook (node_modules/hook): preinstall script "node pre.js"`) ||
		strings.Contains(err.Error(), "plain") || strings.Contains(err.Error(), "node_modules/ok") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(sp.target()); !os.IsNotExist(err) {
		t.Errorf("node_modules exists: %v", err)
	}

	// Without the untrusted one, the trusted one's script runs.
	lock = fmt.Sprintf(`{"lockfileVersion":1,"dependencies":{
		"plain":{"version":"1.0.0","resolved":%q,"integrity":%q},
		"ok":{"version":"1.0.0","resolved":%q,"integrity":%q}}}`, plainURL, plainSum, okURL, okSum)
	writeAt(t, sp.lock(), lock)
	if err := Install(sp.options()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if got := sp.events(t); !equal(got, []string{"ok postinstall"}) {
		t.Errorf("ran %q", got)
	}
}

// A package installed without its scripts, and trusted later, has them run on
// the next install: .npmgo-scripts.json records only scripts that ran.
func TestTrustedLaterRunsNextInstall(t *testing.T) {
	sp := newScriptProject(t)
	ts := newTarballServer(t)
	url, sum := ts.add(t, "late", `,"scripts":`+scriptsJSON("postinstall"))
	sp.addRaw(fmt.Sprintf(`"node_modules/late": {"version":"1.0.0","resolved":%q,"integrity":%q,"hasInstallScript":true}`, url, sum))
	sp.trusting()
	if err, _ := installErr(t, sp, func(o *Options) { o.IgnoreScripts = true }); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err, _ := installErr(t, sp); err == nil {
		t.Fatal("untrusted install succeeded")
	}
	sp.trusting("late")
	err, log := installErr(t, sp)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if !strings.Contains(log, "late@1.0.0 (already installed)") {
		t.Errorf("the package was unpacked again:\n%s", log)
	}
	if got := sp.events(t); !equal(got, []string{"late postinstall"}) {
		t.Errorf("ran %q", got)
	}
	if err, _ := installErr(t, sp); err != nil {
		t.Fatal(err)
	}
	if got := sp.events(t); len(got) != 1 {
		t.Errorf("ran %q, want once", got)
	}
}

// An optional package for another platform is never built: its script does not
// need trusting.
func TestUntrustedOtherPlatformOptional(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/fsev", "fsev", `,"scripts":`+scriptsJSON("install"), `,"optional":true,"os":["aix"],"hasInstallScript":true`)
	sp.trusting()
	if err, log := installErr(t, sp); err != nil {
		t.Fatalf("Install: %v\n%s", err, log)
	}
	if got := sp.events(t); got != nil {
		t.Errorf("ran %q", got)
	}
}

// An alias is trusted by the name it was published under, as in Bun.
func TestTrustedByPublishedName(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/alias", "real-name", `,"scripts":`+scriptsJSON("postinstall"), `,"name":"real-name","hasInstallScript":true`)
	sp.trusting("alias")
	if err, _ := installErr(t, sp); err == nil || !strings.Contains(err.Error(), "real-name (node_modules/alias)") {
		t.Fatalf("err = %v", err)
	}
	sp.trusting("real-name")
	if err, log := installErr(t, sp); err != nil {
		t.Fatalf("Install: %v\n%s", err, log)
	}
	if got := sp.events(t); !equal(got, []string{"real-name postinstall"}) {
		t.Errorf("ran %q", got)
	}
}

// CacheOnly runs no script, trusted or not; its message says which it is.
func TestCacheOnlyMessageSaysTrust(t *testing.T) {
	sp := newScriptProject(t)
	body := tarEntry{name: "index.js", body: "x"}
	sp.add(t, "node_modules/listed", "listed", `,"scripts":{"postinstall":"node a.js"}`, `,"hasInstallScript":true`, body)
	sp.add(t, "node_modules/unlisted", "unlisted", `,"scripts":{"postinstall":"node b.js"}`, `,"hasInstallScript":true`, body)
	sp.trusting("listed")
	sp.writeLock(t, strings.Join(sp.entries, ","))
	idx, err := CachePackages(sp.options())
	if err != nil {
		t.Fatalf("CachePackages: %v", err)
	}
	for name, want := range map[string]string{
		"listed":   "it is in package.json trustedDependencies, but no script runs in CacheOnly mode",
		"unlisted": "it is not in package.json trustedDependencies",
	} {
		err := idx.ImportError(name)
		t.Logf("%s: %v", name, err)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "IgnoreScripts") {
			t.Errorf("ImportError(%s) = %v", name, err)
		}
	}
}

func TestParseLockfileHasInstallScript(t *testing.T) {
	pkgs, err := ParseLockfile([]byte(`{"lockfileVersion":3,"packages":{"":{},
		"node_modules/a":{"version":"1.0.0","hasInstallScript":true},
		"node_modules/b":{"version":"1.0.0"},
		"node_modules/l":{"resolved":"libs/l","link":true},
		"libs/l":{"version":"1.0.0","hasInstallScript":true}}}`))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, p := range pkgs {
		got[p.Path] = p.HasInstallScript
	}
	if !got["node_modules/a"] || got["node_modules/b"] || !got["node_modules/l"] {
		t.Errorf("hasInstallScript = %v", got)
	}
	if lockRecordsScripts([]byte(`{"lockfileVersion":1,"dependencies":{"a":{"version":"1.0.0"}}}`)) {
		t.Error("a v1 lock records hasInstallScript")
	}
}
