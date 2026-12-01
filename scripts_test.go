package npmgo

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

// scriptProject is a clean project whose packages are tarballs written by the
// test. Every script appends to the file in $SCRIPT_LOG.
type scriptProject struct {
	localProject
	log     string
	entries []string

	// trust is written to package.json's trustedDependencies by writeLock. By
	// default it is every package of the lock, so that tests about how scripts
	// run are not about whether they may.
	trust      []string
	ownTrusted bool // trust is as the test set it
}

// writeLock writes the lock, then puts trustedDependencies into package.json,
// creating it or keeping what the test wrote there.
func (sp *scriptProject) writeLock(t *testing.T, packages string) {
	t.Helper()
	sp.localProject.writeLock(t, packages)
	trust := sp.trust
	if !sp.ownTrusted {
		pkgs, err := ParseLockfileFile(sp.lock())
		if err != nil {
			t.Fatal(err)
		}
		trust = []string{}
		for _, p := range pkgs {
			trust = append(trust, trustName(p))
		}
	}
	manifest := map[string]any{"name": "app", "version": "1.0.0"}
	if data, err := os.ReadFile(filepath.Join(sp.root, "package.json")); err == nil {
		if err := json.Unmarshal(data, &manifest); err != nil {
			t.Fatal(err)
		}
	}
	manifest["trustedDependencies"] = trust
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	writeAt(t, filepath.Join(sp.root, "package.json"), string(data))
}

// trusting sets trustedDependencies to exactly these names.
func (sp *scriptProject) trusting(names ...string) {
	sp.trust, sp.ownTrusted = append([]string{}, names...), true
}

func newScriptProject(t *testing.T) *scriptProject {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not on PATH")
	}
	sp := &scriptProject{localProject: newLocalProject(t)}
	sp.log = filepath.Join(filepath.Dir(sp.root), "script.log")
	t.Setenv("SCRIPT_LOG", sp.log)
	return sp
}

// lockedLog collects Logf lines, which arrive concurrently.
type lockedLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *lockedLog) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *lockedLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// logEvent is a script that records which package ran which event.
const logEvent = `echo "$npm_package_name $npm_lifecycle_event" >> "$SCRIPT_LOG"`

func scriptsJSON(events ...string) string {
	parts := make([]string, len(events))
	for i, e := range events {
		parts[i] = fmt.Sprintf("%q:%q", e, logEvent)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// add writes a tarball for a package and a lock entry for it at lockPath. extra
// is added to the entry, manifest to the package.json.
func (sp *scriptProject) add(t *testing.T, lockPath, name, manifest, extra string, files ...tarEntry) {
	t.Helper()
	body := fmt.Sprintf(`{"name":%q,"version":"1.0.0"%s}`, name, manifest)
	tarball := makeTarball(t, append([]tarEntry{{name: "package.json", body: body}}, files...))
	file := strings.NewReplacer("/", "-", "@", "").Replace(lockPath) + ".tgz"
	writeAt(t, filepath.Join(sp.root, "vendor", file), string(tarball))
	sp.entries = append(sp.entries, fmt.Sprintf(`%q: {"version":"1.0.0","resolved":"file:vendor/%s","integrity":%q%s}`,
		lockPath, file, sri(tarball), extra))
}

func (sp *scriptProject) addRaw(entry string) { sp.entries = append(sp.entries, entry) }

func (sp *scriptProject) install(t *testing.T) {
	t.Helper()
	sp.writeLock(t, strings.Join(sp.entries, ","))
	if err := Install(sp.options()); err != nil {
		t.Fatalf("Install: %v", err)
	}
}

func (sp *scriptProject) events(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(sp.log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func equal(a, b []string) bool {
	return strings.Join(a, "\n") == strings.Join(b, "\n")
}

// The bug's case: a package whose postinstall produces a file.
func TestPostinstallWritesFile(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/fetcher", "fetcher", `,"scripts":{"postinstall":"echo binary > bin.out"}`, `,"hasInstallScript":true`)
	sp.install(t)
	got, err := os.ReadFile(filepath.Join(sp.target(), "fetcher", "bin.out"))
	if err != nil || strings.TrimSpace(string(got)) != "binary" {
		t.Fatalf("bin.out = %q, %v", got, err)
	}
}

// Every event runs for every package of a group before the next event, by depth
// then path, dependencies before links, and the project around them all.
func TestLifecycleOrder(t *testing.T) {
	sp := newScriptProject(t)
	all := `,"scripts":` + scriptsJSON("preinstall", "install", "postinstall", "prepare")
	sp.add(t, "node_modules/b", "b", all, "")
	sp.add(t, "node_modules/a", "a", all, "")
	sp.add(t, "node_modules/a/node_modules/deep", "deep", all, "")
	writeAt(t, filepath.Join(sp.root, "libs", "lnk", "package.json"), `{"name":"lnk","version":"1.0.0","scripts":`+
		scriptsJSON("preinstall", "install", "postinstall", "prepare", "prepack")+`}`)
	sp.addRaw(`"node_modules/lnk": {"resolved":"libs/lnk","link":true}, "libs/lnk": {"version":"1.0.0"}`)
	writeAt(t, filepath.Join(sp.root, "package.json"), `{"name":"app","version":"1.0.0","scripts":`+
		scriptsJSON("preinstall", "install", "postinstall", "prepublish", "preprepare", "prepare", "postprepare", "postpack")+`}`)
	sp.install(t)

	want := []string{
		"app preinstall",
		"a preinstall", "b preinstall", "deep preinstall",
		"a install", "b install", "deep install",
		"a postinstall", "b postinstall", "deep postinstall",
		"lnk preinstall", "lnk prepare", "lnk install", "lnk postinstall",
		"app install", "app postinstall", "app prepublish", "app preprepare", "app prepare", "app postprepare",
	}
	if got := sp.events(t); !equal(got, want) {
		t.Errorf("order:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestProjectPreinstallRunsBeforeUnpacking(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/a", "a", "", "")
	writeAt(t, filepath.Join(sp.root, "package.json"),
		`{"name":"app","scripts":{"preinstall":"test ! -e node_modules/a && echo clean >> \"$SCRIPT_LOG\""}}`)
	sp.install(t)
	if got := sp.events(t); !equal(got, []string{"clean"}) {
		t.Errorf("log = %q", got)
	}
}

func TestScriptEnvironment(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/@s/envy", "@s/envy",
		`,"config":{"port":"8080"},"engines":{"node":">=12"},"scripts":{"install":"env > env.out; pwd > cwd.out"}`,
		`,"dev":true`)
	sp.install(t)

	dir := filepath.Join(sp.target(), "@s", "envy")
	data, err := os.ReadFile(filepath.Join(dir, "env.out"))
	if err != nil {
		t.Fatal(err)
	}
	env := "\n" + string(data)
	real, _ := filepath.EvalSymlinks(dir)
	node, _ := exec.LookPath("node")
	cwd, _ := os.Getwd()
	for _, want := range []string{
		"npm_lifecycle_event=install",
		"npm_lifecycle_script=env > env.out; pwd > cwd.out",
		"npm_package_name=@s/envy",
		"npm_package_version=1.0.0",
		"npm_package_json=" + filepath.Join(real, "package.json"),
		"npm_package_resolved=file:" + sp.root,
		"npm_package_integrity=sha512-",
		"npm_package_dev=1",
		"npm_package_config_port=8080",
		"npm_package_engines_node=>=12",
		"npm_node_execpath=" + node,
		"NODE=" + node,
		"INIT_CWD=" + cwd,
		"PATH=" + filepath.Join(real, "node_modules", ".bin"),
	} {
		if !strings.Contains(env, "\n"+want) {
			t.Errorf("env lacks %q", want)
		}
	}
	if !strings.Contains(env, filepath.Join(sp.target(), ".bin")) {
		t.Error("PATH lacks the install directory's .bin")
	}
	got, _ := os.ReadFile(filepath.Join(dir, "cwd.out"))
	if strings.TrimSpace(string(got)) != real {
		t.Errorf("cwd = %q, want %q", got, real)
	}
}

// The default layout: run in the project, with a relative lock and target. A
// dependency's bin must be found from the script's own directory.
func TestScriptsWithRelativePaths(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/tool", "tool", `,"bin":"cli.js"`, "",
		tarEntry{name: "cli.js", body: "#!/bin/sh\necho from-bin >> \"$SCRIPT_LOG\"\n"})
	sp.add(t, "node_modules/user", "user", `,"scripts":{"postinstall":"tool; env > env.out"}`, "")
	sp.writeLock(t, strings.Join(sp.entries, ","))

	t.Chdir(sp.root)
	if err := Install(Options{CacheDir: sp.cache, Registry: deadRegistry}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if got := sp.events(t); !equal(got, []string{"from-bin"}) {
		t.Errorf("log = %q", got)
	}
	data, err := os.ReadFile(filepath.Join(sp.target(), "user", "env.out"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, "npm_package_json="); ok && !filepath.IsAbs(value) {
			t.Errorf("npm_package_json = %q", value)
		}
		if value, ok := strings.CutPrefix(line, "PATH="); ok {
			if first := strings.Split(value, ":")[0]; !filepath.IsAbs(first) {
				t.Errorf("PATH starts with %q", first)
			}
		}
	}
}

// A link's script runs where the package really is.
func TestLinkScriptRunsInItsSource(t *testing.T) {
	sp := newScriptProject(t)
	src := filepath.Join(sp.root, "libs", "lnk")
	writeAt(t, filepath.Join(src, "package.json"), `{"name":"lnk","version":"1.0.0","scripts":{"prepare":"pwd > built"}}`)
	sp.addRaw(`"node_modules/lnk": {"resolved":"libs/lnk","link":true}, "libs/lnk": {"version":"1.0.0"}`)
	sp.install(t)
	real, _ := filepath.EvalSymlinks(src)
	if got, err := os.ReadFile(filepath.Join(src, "built")); err != nil || strings.TrimSpace(string(got)) != real {
		t.Errorf("built = %q, %v", got, err)
	}
}

// prepare runs for a link only: a published package was prepared before it was.
func TestPrepareNotRunForPublishedPackage(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/a", "a", `,"scripts":`+scriptsJSON("prepare"), "")
	sp.install(t)
	if got := sp.events(t); got != nil {
		t.Errorf("ran %q", got)
	}
}

func TestBundledPackageScriptRuns(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/parent", "parent", "", "", []tarEntry{
		{name: "node_modules/inner/package.json", body: `{"name":"inner","version":"1.0.0","scripts":` + scriptsJSON("postinstall") + `}`},
	}...)
	sp.addRaw(`"node_modules/parent/node_modules/inner": {"version":"1.0.0","inBundle":true}`)
	sp.install(t)
	if got := sp.events(t); !equal(got, []string{"inner postinstall"}) {
		t.Errorf("ran %q", got)
	}
}

func TestProductionSkipsDevScripts(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/a", "a", `,"scripts":`+scriptsJSON("postinstall"), `,"dev":true`)
	sp.add(t, "node_modules/b", "b", `,"scripts":`+scriptsJSON("postinstall"), "")
	sp.writeLock(t, strings.Join(sp.entries, ","))
	opts := sp.options()
	opts.Production = true
	if err := Install(opts); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if got := sp.events(t); !equal(got, []string{"b postinstall"}) {
		t.Errorf("ran %q", got)
	}
}

func TestIgnoreScriptsRunsNothingAndSaysSo(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/a", "a", `,"bin":"cli.js","scripts":`+scriptsJSON("preinstall", "postinstall"), "",
		tarEntry{name: "cli.js", body: "x"})
	writeAt(t, filepath.Join(sp.root, "package.json"), `{"name":"app","scripts":`+scriptsJSON("preinstall", "prepare")+`}`)
	sp.writeLock(t, strings.Join(sp.entries, ","))

	var logged lockedLog
	opts := sp.options()
	opts.IgnoreScripts = true
	opts.Logf = logged.logf
	if err := Install(opts); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if got := sp.events(t); got != nil {
		t.Errorf("ran %q", got)
	}
	text := logged.text()
	for _, want := range []string{"a@1.0.0: preinstall script not run", "a@1.0.0: postinstall script not run", "project: prepare script not run"} {
		if !strings.Contains(text, want) {
			t.Errorf("log lacks %q:\n%s", want, text)
		}
	}
	// As npm: --ignore-scripts does not stop bin links.
	if _, err := os.Lstat(filepath.Join(sp.target(), ".bin", "a")); err != nil {
		t.Error(err)
	}
}

func TestNoNodeFailsNamingPackageAndScript(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/needy", "needy", `,"scripts":{"postinstall":"node fetch.js"}`, "")
	sp.writeLock(t, strings.Join(sp.entries, ","))
	t.Setenv("PATH", t.TempDir())
	err := Install(sp.options())
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"node_modules/needy", "postinstall", "node fetch.js", "not on PATH"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
}

// Node being absent is the machine's problem, not the package's: an optional
// package does not excuse it.
func TestNoNodeNotToleratedForOptional(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/opt", "opt", `,"scripts":{"postinstall":"node fetch.js"}`, `,"optional":true`)
	sp.writeLock(t, strings.Join(sp.entries, ","))
	t.Setenv("PATH", t.TempDir())
	if err := Install(sp.options()); err == nil || !strings.Contains(err.Error(), "node_modules/opt") {
		t.Fatalf("err = %v", err)
	}
}

// With nothing to run, an install stays free of node.
func TestNoScriptsNeedsNoNode(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/plain", "plain", "", "")
	sp.writeLock(t, strings.Join(sp.entries, ","))
	t.Setenv("PATH", t.TempDir())
	if err := Install(sp.options()); err != nil {
		t.Fatalf("Install: %v", err)
	}
}

func TestScriptFailureNamesPackageAndOutput(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/bad", "bad", `,"scripts":{"postinstall":"echo the reason; exit 3"}`, "")
	sp.writeLock(t, strings.Join(sp.entries, ","))
	err := Install(sp.options())
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"node_modules/bad", "postinstall", "exit status 3", "the reason"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
}

func TestOptionalScriptFailureRemovesPackage(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/opt", "opt", `,"scripts":{"preinstall":"exit 1","postinstall":"echo ran >> \"$SCRIPT_LOG\""}`, `,"optional":true`)
	sp.add(t, "node_modules/ok", "ok", `,"scripts":`+scriptsJSON("postinstall"), "")
	sp.install(t)
	if _, err := os.Stat(filepath.Join(sp.target(), "opt")); err == nil {
		t.Error("the failed optional package is still there")
	}
	if got := sp.events(t); !equal(got, []string{"ok postinstall"}) {
		t.Errorf("ran %q", got)
	}
}

func TestOptionalOtherPlatformScriptNotRun(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/opt", "opt", `,"scripts":`+scriptsJSON("postinstall"), `,"optional":true,"os":["aix"]`)
	sp.install(t)
	if got := sp.events(t); got != nil {
		t.Errorf("ran %q", got)
	}
}

func TestListMatches(t *testing.T) {
	cases := []struct {
		list []string
		want bool
	}{
		{nil, true}, {[]string{"linux"}, true}, {[]string{"darwin"}, false},
		{[]string{"darwin", "linux"}, true}, {[]string{"!linux"}, false},
		{[]string{"!darwin"}, true}, {[]string{"!darwin", "win32"}, false},
	}
	for _, tc := range cases {
		if got := listMatches(tc.list, "linux"); got != tc.want {
			t.Errorf("listMatches(%v) = %v", tc.list, got)
		}
	}
}

// A package left by an install that ran no scripts is there at the right version
// and was never built: the state this bug leaves behind.
func TestScriptsRunOnceForLeftoverPackage(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/a", "a", `,"scripts":`+scriptsJSON("postinstall"), "")
	writeAt(t, filepath.Join(sp.target(), "a", "package.json"), `{"name":"a","version":"1.0.0","scripts":`+scriptsJSON("postinstall")+`}`)

	sp.install(t)
	sp.install(t)
	if got := sp.events(t); !equal(got, []string{"a postinstall"}) {
		t.Errorf("ran %q, want once", got)
	}

	// Removing the package loses what its script built, so it runs again.
	if err := os.RemoveAll(filepath.Join(sp.target(), "a")); err != nil {
		t.Fatal(err)
	}
	sp.install(t)
	if got := sp.events(t); len(got) != 2 {
		t.Errorf("ran %q, want twice", got)
	}
}

// A failed install records nothing, so its scripts run again next time.
func TestFailedScriptRunsAgain(t *testing.T) {
	sp := newScriptProject(t)
	flag := filepath.Join(filepath.Dir(sp.root), "fixed")
	sp.add(t, "node_modules/a", "a", fmt.Sprintf(`,"scripts":{"postinstall":"test -e %s"}`, flag), "")
	sp.writeLock(t, strings.Join(sp.entries, ","))
	if err := Install(sp.options()); err == nil {
		t.Fatal("no error")
	}
	writeAt(t, flag, "")
	if err := Install(sp.options()); err != nil {
		t.Fatalf("second Install: %v", err)
	}
}

func TestBinLinks(t *testing.T) {
	sp := newScriptProject(t)
	cli := tarEntry{name: "lib/cli.js", body: "#!/bin/sh\necho from-bin >> \"$SCRIPT_LOG\"\n"}
	sp.add(t, "node_modules/@s/tool", "@s/tool", `,"bin":"lib/cli.js"`, "", cli)
	sp.add(t, "node_modules/multi", "multi", `,"bin":{"one":"lib/cli.js","../../evil":"lib/cli.js","gone":"nope.js"}`, "", cli)
	sp.add(t, "node_modules/multi/node_modules/nested", "nested", `,"bin":{"inner-bin":"lib/cli.js"}`, "", cli)
	sp.add(t, "node_modules/user", "user", `,"scripts":{"postinstall":"tool"}`, "")
	sp.install(t)

	dest, err := os.Readlink(filepath.Join(sp.target(), ".bin", "tool"))
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join("..", "@s", "tool", "lib", "cli.js"); dest != want {
		t.Errorf("link = %q, want %q", dest, want)
	}
	if info, err := os.Stat(filepath.Join(sp.target(), ".bin", "one")); err != nil || info.Mode().Perm()&0o100 == 0 {
		t.Errorf("one: %v, %v", info, err)
	}
	if _, err := os.Lstat(filepath.Join(sp.target(), "multi", "node_modules", ".bin", "inner-bin")); err != nil {
		t.Errorf("nested bin: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(sp.target(), ".bin", "gone")); err == nil {
		t.Error("linked a bin with no file")
	}
	if _, err := os.Lstat(filepath.Join(sp.root, "evil")); err == nil {
		t.Error("a bin name climbed out of .bin")
	}
	// A dependency's bin is on the script's PATH.
	if got := sp.events(t); !equal(got, []string{"from-bin"}) {
		t.Errorf("log = %q", got)
	}
}

// binding.gyp with no install script means node-gyp rebuild, unless gypfile:false.
func TestBindingGypDefault(t *testing.T) {
	sp := newScriptProject(t)
	gyp := tarEntry{name: "binding.gyp", body: "{}"}
	sp.add(t, "node_modules/native", "native", "", "", gyp)
	sp.add(t, "node_modules/off", "off", `,"gypfile":false`, "", gyp)
	sp.add(t, "node_modules/own", "own", `,"scripts":{"preinstall":"true"}`, "", gyp)

	bin := t.TempDir()
	writeAt(t, filepath.Join(bin, "node-gyp"), "#!/bin/sh\necho \"$npm_package_name node-gyp $1\" >> \"$SCRIPT_LOG\"\n")
	if err := os.Chmod(filepath.Join(bin, "node-gyp"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	sp.install(t)
	if got := sp.events(t); !equal(got, []string{"native node-gyp rebuild"}) {
		t.Errorf("ran %q", got)
	}
}

func TestGitDependencyScripts(t *testing.T) {
	repo := newLocalRepo(t)
	withPost := repo.commit(map[string]string{
		"package.json": `{"name":"gitdep","version":"1.0.0","scripts":` + scriptsJSON("postinstall") + `}`,
	})
	withPrepare := repo.commit(map[string]string{
		"package.json": `{"name":"gitdep","version":"1.0.0","scripts":{"prepare":"tsc"}}`,
	})

	t.Run("postinstall runs", func(t *testing.T) {
		sp := newScriptProject(t)
		sp.addRaw(gitLock("git+" + repo.url() + "#" + withPost))
		sp.install(t)
		if got := sp.events(t); !equal(got, []string{"gitdep postinstall"}) {
			t.Errorf("ran %q", got)
		}
	})
	t.Run("prepare fails by name", func(t *testing.T) {
		sp := newScriptProject(t)
		sp.addRaw(gitLock("git+" + repo.url() + "#" + withPrepare))
		sp.writeLock(t, strings.Join(sp.entries, ","))
		err := Install(sp.options())
		if err == nil || !strings.Contains(err.Error(), "node_modules/gitdep") || !strings.Contains(err.Error(), "prepare") {
			t.Fatalf("err = %v", err)
		}
		opts := sp.options()
		opts.IgnoreScripts = true
		if err := Install(opts); err != nil {
			t.Fatalf("with IgnoreScripts: %v", err)
		}
	})
}

// A copied directory is packed by npm, which runs its prepare first.
func TestCopiedDirectoryPrepareFailsByName(t *testing.T) {
	sp := newScriptProject(t)
	writeAt(t, filepath.Join(sp.root, "libs", "cp", "package.json"), `{"name":"cp","version":"1.0.0","scripts":{"prepare":"tsc"}}`)
	sp.addRaw(`"node_modules/cp": {"version":"1.0.0","resolved":"file:libs/cp"}`)
	sp.writeLock(t, strings.Join(sp.entries, ","))
	if err := Install(sp.options()); err == nil || !strings.Contains(err.Error(), "node_modules/cp") {
		t.Fatalf("err = %v", err)
	}
}

// CacheOnly mode caches a package with a script, and fails only on importing it:
// a lock full of tooling must not stop a build that never touches it.
func TestCacheOnlyInstallScript(t *testing.T) {
	sp := newScriptProject(t)
	body := tarEntry{name: "index.js", body: "x"}
	sp.add(t, "node_modules/empty", "empty", `,"scripts":{"postinstall":"node fetch.js"}`, `,"hasInstallScript":true`, body)
	sp.add(t, "node_modules/native", "native", "", "", body, tarEntry{name: "binding.gyp", body: "{}"})
	sp.add(t, "node_modules/plain", "plain", "", "", body)
	sp.writeLock(t, strings.Join(sp.entries, ","))

	idx, err := CachePackages(sp.options())
	if err != nil {
		t.Fatalf("CachePackages: %v", err)
	}
	if err := idx.ImportError("plain"); err != nil {
		t.Errorf("plain: %v", err)
	}
	if err := idx.ImportError("not-in-the-lock"); err != nil {
		t.Errorf("unknown package: %v", err)
	}
	for name, script := range map[string]string{"empty": "node fetch.js", "native/sub": "node-gyp rebuild"} {
		err := idx.ImportError(name)
		if err == nil || !strings.Contains(err.Error(), strings.Split(name, "/")[0]) || !strings.Contains(err.Error(), script) {
			t.Errorf("ImportError(%s) = %v", name, err)
		}
		if _, _, ok := idx.ResolveImport(name, "", ""); ok {
			t.Errorf("%s resolved", name)
		}
	}

	opts := sp.options()
	opts.IgnoreScripts = true
	idx, err = CachePackages(opts)
	if err != nil {
		t.Fatalf("CachePackages: %v", err)
	}
	if err := idx.ImportError("empty"); err != nil {
		t.Errorf("with IgnoreScripts: %v", err)
	}
}

// Published manifests are not all well formed: dunder-proto has "main": false.
// None of that may stop an install, or stop the package resolving in CacheOnly.
func TestOddManifests(t *testing.T) {
	sp := newScriptProject(t)
	sp.add(t, "node_modules/nomain", "nomain", `,"main":false,"scripts":`+scriptsJSON("postinstall"), "")
	sp.add(t, "node_modules/oddscript", "oddscript", `,"scripts":{"test":7,"postinstall":"`+`echo oddscript >> \"$SCRIPT_LOG\""}`, "")
	sp.add(t, "node_modules/oddgyp", "oddgyp", `,"gypfile":"yes","bin":7,"scripts":[]`, "")
	body := []tarEntry{{name: "package.json", body: "not json"}}
	tarball := makeTarball(t, body)
	writeAt(t, filepath.Join(sp.root, "vendor", "broken.tgz"), string(tarball))
	sp.addRaw(`"node_modules/broken": {"version":"1.0.0","resolved":"file:vendor/broken.tgz"}`)
	sp.writeLock(t, strings.Join(sp.entries, ","))

	var logged lockedLog
	opts := sp.options()
	opts.Logf = logged.logf
	if err := Install(opts); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if got := sp.events(t); !equal(got, []string{"nomain postinstall", "oddscript"}) {
		t.Errorf("ran %q", got)
	}
	if !strings.Contains(logged.text(), "node_modules/broken: no scripts run") {
		t.Errorf("the unreadable manifest was not reported:\n%s", logged.text())
	}
}

// The extra manifest fields must not make a package unresolvable that was
// resolvable before they were read.
func TestOddScriptsDoNotBreakResolution(t *testing.T) {
	r, err := OpenTarball(writeTarball(t, map[string]string{
		"package.json": `{"name":"x","main":"i.js","scripts":{"test":7},"gypfile":"yes","bin":7}`,
		"i.js":         "x",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if pj, err := r.ReadPackageJSON(); err != nil || pj.Main != "i.js" {
		t.Errorf("pj = %+v, %v", pj, err)
	}
}

// "main": false is a package like any other in every mode: its entry falls back
// to index.js, and neither caching nor resolution stops at it.
func TestMainFalseResolves(t *testing.T) {
	lp := newLocalProject(t)
	tarball := makeTarball(t, []tarEntry{
		{name: "package.json", body: `{"name":"nomain","version":"1.0.0","main":false,"module":7}`},
		{name: "index.js", body: "x"},
	})
	writeAt(t, filepath.Join(lp.root, "vendor", "nomain.tgz"), string(tarball))
	lp.writeLock(t, `"node_modules/nomain": {"version":"1.0.0","resolved":"file:vendor/nomain.tgz"}`)
	idx, err := CachePackages(lp.options())
	if err != nil {
		t.Fatalf("CachePackages: %v", err)
	}
	if _, file, ok := idx.ResolveImport("nomain", "", ""); !ok || file != "index.js" {
		t.Errorf("ResolveImport = (%q, %v)", file, ok)
	}
}

func TestBinEntries(t *testing.T) {
	cases := []struct {
		pj   string
		want []string
	}{
		{`{"name":"@s/x","bin":"a.js"}`, []string{"x"}},
		{`{"name":"x","bin":{"p":"a","q":"b"}}`, []string{"p", "q"}},
		{`{"name":"x"}`, nil},
		{`{"name":"x","bin":7}`, nil},
	}
	for _, tc := range cases {
		dir := t.TempDir()
		writeAt(t, filepath.Join(dir, "package.json"), tc.pj)
		pj, _, err := readManifest(dir)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for name := range pj.binEntries() {
			got = append(got, name)
		}
		sort.Strings(got)
		if !equal(got, tc.want) {
			t.Errorf("%s = %v", tc.pj, got)
		}
	}
}
