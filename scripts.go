package npmgo

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// rootEvents are the scripts npm runs for the project itself after installing
// its dependencies. Its preinstall runs before they are unpacked.
var rootEvents = []string{"install", "postinstall", "prepublish", "preprepare", "prepare", "postprepare"}

// packEvents are the scripts npm runs in a git dependency's clone, or a copied
// directory, before packing it. For a git dependency it first installs that
// repository's devDependencies. A lock records neither, so npmgo cannot run them.
var packEvents = []string{"prepare", "prepack"}

// defaultGypScript is what npm runs for a package with a binding.gyp and no
// install or preinstall script of its own.
const defaultGypScript = "node-gyp rebuild"

// doneFile records, in the install directory, which packages' scripts finished.
// "Already installed" cannot say: a package unpacked by an install that stopped
// partway, or by an npmgo that ran no scripts, is there and was never built.
const doneFile = ".npmgo-scripts.json"

// lifecycleScript returns the command for one event of a package. has reports
// whether a package-relative file exists, for the binding.gyp default.
func lifecycleScript(pj *PackageJSON, event string, has func(string) bool) string {
	if s := pj.Scripts[event]; s != "" {
		return s
	}
	if event == "install" && pj.Scripts["preinstall"] == "" &&
		string(pj.Gypfile) != "false" && has("binding.gyp") {
		return defaultGypScript
	}
	return ""
}

// buildNode is one installed package that has scripts to run or bins to link.
type buildNode struct {
	p      Package
	dir    string // where the package really is, which a link's target differs from
	target string // where it is installed
	root   string // the directory of the lock file
	pj     *PackageJSON
	raw    map[string]any
}

// builder runs the lifecycle of one install.
type builder struct {
	opts    Options
	root    string
	initCwd string
	node    string // resolved on the first script
	done    map[string]string
	ran     map[string]bool // lock paths whose scripts ran in this install
	dropped map[string]bool // optional packages removed after a script failed
	bins    map[string]bool // bin links made in this install; the first of a name stays
	trusted trustSet        // dependencies whose scripts may run
}

func newBuilder(opts Options) *builder {
	cwd, _ := os.Getwd()
	return &builder{
		opts:    opts,
		root:    filepath.Dir(opts.LockfilePath),
		initCwd: cwd,
		done:    make(map[string]string),
		ran:     make(map[string]bool),
		dropped: make(map[string]bool),
		bins:    make(map[string]bool),
	}
}

// readManifest reads a package.json both as the fields npmgo uses and as raw
// JSON, which the script environment flattens.
func readManifest(dir string) (*PackageJSON, map[string]any, error) {
	data, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return nil, nil, err
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, nil, fmt.Errorf("parse package.json: %w", err)
	}
	var pj PackageJSON
	if err := json.Unmarshal(data, &pj); err != nil {
		return nil, nil, fmt.Errorf("parse package.json: %w", err)
	}
	return &pj, raw, nil
}

func hasFileIn(dir string) func(string) bool {
	return func(name string) bool {
		_, err := os.Stat(filepath.Join(dir, name))
		return err == nil
	}
}

// loadNode reads an installed package. An entry with nothing on disk is an
// optional package whose failure has already been reported, and yields nil.
func (b *builder) loadNode(p Package) (*buildNode, error) {
	target := installTarget(b.root, b.opts.TargetDir, p.Path)
	dir, err := filepath.EvalSymlinks(target)
	if err != nil {
		return nil, nil
	}
	// A relative target stays relative through EvalSymlinks, and a script's PATH
	// has to mean the same thing from the script's own directory.
	if dir, err = filepath.Abs(dir); err != nil {
		return nil, err
	}
	pj, raw, err := readManifest(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		// As npm: an unreadable manifest declares no scripts. It is said here,
		// since it may well have had some.
		b.opts.logf("  ⚠ %s: no scripts run or bins linked: %v", p.Path, err)
		return nil, nil
	}
	return &buildNode{p: p, dir: dir, target: target, root: b.root, pj: pj, raw: raw}, nil
}

// buildPackages does what npm does once packages are unpacked: dependencies
// first, then links, each in depth order. Bin links are made under IgnoreScripts
// too, as npm makes them. fresh holds the packages unpacked by this install.
func (b *builder) buildPackages(work []Package, fresh map[string]bool) error {
	b.readDone()
	var deps, links []*buildNode
	for _, p := range work {
		n, err := b.loadNode(p)
		if err != nil {
			return err
		}
		if n == nil {
			continue
		}
		if fresh[p.Path] || (p.InBundle && fresh[p.BundledIn]) {
			delete(b.done, p.Path)
		}
		if p.Link {
			links = append(links, n)
		} else {
			deps = append(deps, n)
		}
	}
	for _, nodes := range [][]*buildNode{deps, links} {
		sort.Slice(nodes, func(i, j int) bool {
			a, c := nodes[i].p.Path, nodes[j].p.Path
			if pkgDepth(a) != pkgDepth(c) {
				return pkgDepth(a) < pkgDepth(c)
			}
			return a < c
		})
	}
	if b.opts.IgnoreScripts {
		b.reportIgnored(append(deps, links...))
	} else {
		if err := b.checkTrustedNodes(append(deps, links...)); err != nil {
			return err
		}
		if err := b.checkPacked(deps); err != nil {
			return err
		}
	}

	if err := b.build(deps, false); err != nil {
		return err
	}
	if err := b.build(links, true); err != nil {
		return err
	}
	return b.writeDone()
}

// checkTrustedNodes is checkTrusted again on what was unpacked, which is what
// runs: a lock whose hasInstallScript is missing or wrong must not let an
// untrusted script through, nor leave it silently unrun.
func (b *builder) checkTrustedNodes(nodes []*buildNode) error {
	var found []untrustedScript
	for _, n := range nodes {
		if b.trusted.has(n.p) || (n.p.Optional && !platformMatches(n.p)) {
			continue
		}
		events := []string{"preinstall", "install", "postinstall"}
		if n.p.Link {
			events = append(events, "prepare")
		}
		for _, event := range events {
			if s := lifecycleScript(n.pj, event, hasFileIn(n.dir)); s != "" {
				found = append(found, untrustedScript{path: n.p.Path, name: trustName(n.p), event: event, script: s})
				break
			}
		}
	}
	if len(found) > 0 {
		return untrustedError(found, " (found in the unpacked packages; the lock file did not record them)")
	}
	return nil
}

// packedFromSource reports whether npm would have packed this package from
// source, running its packEvents, rather than unpack a published tarball.
func (b *builder) packedFromSource(p Package) bool {
	if isGitURL(p.Resolved) {
		return true
	}
	if p.Link || !isLocalRef(p.Resolved) {
		return false
	}
	src, err := readLocal(p, b.root)
	return err == nil && src.isDir
}

// checkPacked fails on a package npm would have built from source before any
// script runs, rather than install it unbuilt.
func (b *builder) checkPacked(nodes []*buildNode) error {
	for _, n := range nodes {
		for _, event := range packEvents {
			if s := n.pj.Scripts[event]; s != "" && b.packedFromSource(n.p) {
				return fmt.Errorf("%s: has a %s script (%q), which npm runs on the package's source before packing it, "+
					"and npmgo cannot; commit its build output, or use --ignore-scripts to install it unbuilt", n.p.Path, event, s)
			}
		}
	}
	return nil
}

// reportIgnored says which scripts IgnoreScripts left unrun.
func (b *builder) reportIgnored(nodes []*buildNode) {
	for _, n := range nodes {
		events := []string{"preinstall", "install", "postinstall"}
		if n.p.Link {
			events = append(events, "prepare")
		} else if b.packedFromSource(n.p) {
			events = append(events, packEvents...)
		}
		for _, event := range events {
			if s := lifecycleScript(n.pj, event, hasFileIn(n.dir)); s != "" {
				b.opts.logf("  ⚠ %s@%s: %s script not run (ignore-scripts)", packageName(n.p.Path), n.p.Version, event)
			}
		}
	}
}

// build runs one group through npm's sequence. Each event runs for every package
// of the group before the next event starts.
func (b *builder) build(nodes []*buildNode, links bool) error {
	sequence := func(events ...string) error {
		if b.opts.IgnoreScripts {
			return nil
		}
		for _, event := range events {
			if err := b.runEvent(nodes, event); err != nil {
				return err
			}
		}
		return nil
	}

	if err := sequence("preinstall"); err != nil {
		return err
	}
	// A link's bins may be what its prepare script builds.
	if links {
		if err := sequence("prepare"); err != nil {
			return err
		}
	}
	for _, n := range nodes {
		if !b.dropped[n.p.Path] {
			b.linkBins(n)
		}
	}
	return sequence("install", "postinstall")
}

func (n *buildNode) doneKey() string {
	return n.p.Version + "|" + n.p.Integrity + "|" + n.p.Resolved
}

func (b *builder) runEvent(nodes []*buildNode, event string) error {
	for _, n := range nodes {
		script := lifecycleScript(n.pj, event, hasFileIn(n.dir))
		if script == "" || b.dropped[n.p.Path] || b.done[n.p.Path] == n.doneKey() {
			continue
		}
		name := packageName(n.p.Path)
		if n.p.Optional && !platformMatches(n.p) {
			b.opts.logf("  - %s@%s: %s script not run (not this platform; npm would not install it)", name, n.p.Version, event)
			continue
		}
		if !b.trusted.has(n.p) {
			continue // checkTrustedNodes has refused any that would get here
		}
		if err := b.requireNode(n.p.Path, event, script); err != nil {
			return err
		}

		b.opts.logf("  > %s@%s %s: %s", name, n.p.Version, event, script)
		out, err := b.run(n.dir, script, event, n.env())
		if err != nil {
			err = fmt.Errorf("%s: %s script %q failed: %w%s", n.p.Path, event, script, err, outputTail(out))
			if !n.p.Optional {
				return err
			}
			// As npm: an optional package that cannot be built is left out.
			b.opts.logf("  ⚠ %s@%s removed (optional): %v", name, n.p.Version, err)
			b.dropped[n.p.Path] = true
			if path.Clean(n.p.Path) == n.p.Path {
				os.RemoveAll(n.target)
			}
			continue
		}
		b.ran[n.p.Path] = true
	}
	for _, n := range nodes {
		if b.ran[n.p.Path] && !b.dropped[n.p.Path] && event == "postinstall" {
			b.done[n.p.Path] = n.doneKey()
		}
	}
	return nil
}

// requireNode finds node for the first script. A script may name it or not, but
// scripts are written for a machine that has it, and one that fails halfway
// through for lack of it is harder to read than this.
func (b *builder) requireNode(entry, event, script string) error {
	if b.node != "" {
		return nil
	}
	node, err := exec.LookPath("node")
	if err != nil {
		return fmt.Errorf("%s: %s script %q needs node, which is not on PATH; install it, or use --ignore-scripts", entry, event, script)
	}
	b.node, err = filepath.Abs(node)
	return err
}

// run executes a script in dir through the system shell, as npm does.
func (b *builder) run(dir, script, event string, extra []string) ([]byte, error) {
	shell, flag := "sh", "-c"
	if runtime.GOOS == "windows" {
		shell, flag = "cmd", "/c"
	}
	cmd := exec.Command(shell, flag, script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), b.baseEnv(dir, script, event)...)
	cmd.Env = append(cmd.Env, extra...)
	return cmd.CombinedOutput()
}

// baseEnv is the environment every script gets, on top of the caller's. npm's
// own npm_execpath is left out: there is no npm here for a script to call.
func (b *builder) baseEnv(dir, script, event string) []string {
	env := []string{
		"PATH=" + b.scriptPath(dir),
		"npm_lifecycle_event=" + event,
		"npm_lifecycle_script=" + script,
		"npm_package_json=" + filepath.Join(dir, "package.json"),
		"npm_command=install",
		"npm_config_user_agent=npmgo",
		"npm_node_execpath=" + b.node,
		"NODE=" + b.node,
		"INIT_CWD=" + b.initCwd,
	}
	if gyp, err := exec.LookPath("node-gyp"); err == nil {
		env = append(env, "npm_config_node_gyp="+gyp)
	}
	return env
}

// scriptPath is the node_modules/.bin of the package and of each directory above
// it, then the install directory's own, then the caller's PATH.
func (b *builder) scriptPath(dir string) string {
	var parts []string
	for p := dir; ; p = filepath.Dir(p) {
		parts = append(parts, filepath.Join(p, "node_modules", ".bin"))
		if p == filepath.Dir(p) {
			break
		}
	}
	if target, err := filepath.Abs(b.opts.TargetDir); err == nil {
		if bin := filepath.Join(target, ".bin"); !slices.Contains(parts, bin) {
			parts = append(parts, bin)
		}
	}
	return strings.Join(append(parts, os.Getenv("PATH")), string(os.PathListSeparator))
}

// env is what npm adds for a package of the tree.
func (n *buildNode) env() []string {
	flag := func(b bool) string {
		if b {
			return "1"
		}
		return ""
	}
	return append(packageEnv(n.raw),
		"npm_package_resolved="+n.resolved(),
		"npm_package_integrity="+n.p.Integrity,
		"npm_package_optional="+flag(n.p.Optional),
		"npm_package_dev="+flag(n.p.Dev),
		"npm_package_peer="+flag(n.p.Peer),
		"npm_package_dev_optional="+flag(n.p.DevOptional && !n.p.Dev && !n.p.Optional),
	)
}

// resolved is the package's source as npm reports it to a script, where a local
// path is absolute.
func (n *buildNode) resolved() string {
	if !isLocal(n.p) {
		return n.p.Resolved
	}
	ref := strings.TrimPrefix(n.p.Resolved, "file:")
	if filepath.IsAbs(ref) {
		return n.p.Resolved
	}
	abs, err := filepath.Abs(filepath.Join(n.root, ref))
	if err != nil {
		return n.p.Resolved
	}
	return "file:" + abs
}

// packageEnv flattens the package.json fields npm exposes to scripts.
func packageEnv(raw map[string]any) []string {
	var env []string
	var add func(key string, v any)
	add = func(key string, v any) {
		switch v := v.(type) {
		case nil:
			env = append(env, key+"=")
		case bool:
			if v {
				env = append(env, key+"=true")
			} else {
				env = append(env, key+"=")
			}
		case string:
			env = append(env, key+"="+v)
		case float64:
			env = append(env, key+"="+strconv.FormatFloat(v, 'f', -1, 64))
		case []any:
			for i, item := range v {
				add(key+"_"+strconv.Itoa(i), item)
			}
		case map[string]any:
			for k, item := range v {
				add(key+"_"+k, item)
			}
		}
	}
	for _, field := range []string{"name", "version", "config", "engines", "bin"} {
		if v, ok := raw[field]; ok {
			add("npm_package_"+field, v)
		}
	}
	return env
}

func outputTail(out []byte) string {
	const keep = 2000
	s := strings.TrimSpace(string(out))
	if s == "" {
		return ""
	}
	if len(s) > keep {
		s = "..." + s[len(s)-keep:]
	}
	return "\n" + s
}

// linkBins links a package's executables into the .bin beside it, relative as
// npm makes them. A bin that names no file is reported and passed over, and one
// that climbs out of its package is not linked. The first package of a name wins.
func (b *builder) linkBins(n *buildNode) {
	bins := n.pj.binEntries()
	if len(bins) == 0 {
		return
	}
	modules := n.target
	for range strings.Split(packageName(n.p.Path), "/") {
		modules = filepath.Dir(modules)
	}
	binDir := filepath.Join(modules, ".bin")

	names := make([]string, 0, len(bins))
	for name := range bins {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		rel := filepath.FromSlash(normalizeTarPath(bins[name]))
		file := filepath.Join(n.dir, rel)
		link := filepath.Join(binDir, path.Base(name))
		if b.bins[link] {
			continue
		}
		if err := makeBin(file, filepath.Join(n.target, rel), link); err != nil {
			b.opts.logf("  ⚠ %s: bin %s not linked: %v", n.p.Path, name, err)
			continue
		}
		b.bins[link] = true
	}
}

func makeBin(file, installed, link string) error {
	info, err := os.Stat(file)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		return err
	}
	if err := os.Chmod(file, info.Mode().Perm()|0o111); err != nil {
		return err
	}
	dest, err := filepath.Rel(filepath.Dir(link), installed)
	if err != nil {
		return err
	}
	os.Remove(link)
	return os.Symlink(dest, link)
}

// runRootEvents runs the project's own scripts for the given events. A directory
// with a lock and no package.json has none.
func (b *builder) runRootEvents(events ...string) error {
	dir, err := filepath.Abs(b.root)
	if err != nil {
		return err
	}
	pj, raw, err := readManifest(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("package.json: %w", err)
	}
	for _, event := range events {
		script := lifecycleScript(pj, event, hasFileIn(dir))
		if script == "" {
			continue
		}
		if b.opts.IgnoreScripts {
			b.opts.logf("  ⚠ project: %s script not run (ignore-scripts)", event)
			continue
		}
		if err := b.requireNode("package.json", event, script); err != nil {
			return err
		}
		b.opts.logf("  > project %s: %s", event, script)
		out, err := b.run(dir, script, event, packageEnv(raw))
		if s := strings.TrimSpace(string(out)); s != "" {
			b.opts.logf("%s", s)
		}
		if err != nil {
			return fmt.Errorf("package.json: %s script %q failed: %w", event, script, err)
		}
	}
	return nil
}

func (b *builder) donePath() string { return filepath.Join(b.opts.TargetDir, doneFile) }

func (b *builder) readDone() {
	if data, err := os.ReadFile(b.donePath()); err == nil {
		json.Unmarshal(data, &b.done) // an unreadable record only reruns scripts
	}
}

func (b *builder) writeDone() error {
	if len(b.done) == 0 {
		return nil
	}
	data, err := json.MarshalIndent(b.done, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(b.donePath(), data, 0o644)
}

// platformMatches applies a lock entry's os and cpu lists as npm does.
func platformMatches(p Package) bool {
	nodeOS := map[string]string{"windows": "win32"}[runtime.GOOS]
	if nodeOS == "" {
		nodeOS = runtime.GOOS
	}
	nodeArch := map[string]string{"amd64": "x64", "386": "ia32"}[runtime.GOARCH]
	if nodeArch == "" {
		nodeArch = runtime.GOARCH
	}
	return listMatches(p.OS, nodeOS) && listMatches(p.CPU, nodeArch)
}

// listMatches reports whether value passes a list that may hold plain names and
// "!name" exclusions.
func listMatches(list []string, value string) bool {
	if len(list) == 0 {
		return true
	}
	match, negated := false, 0
	for _, item := range list {
		if name, ok := strings.CutPrefix(item, "!"); ok {
			if name == value {
				return false
			}
			negated++
		} else if item == value {
			match = true
		}
	}
	return match || negated == len(list)
}

// unrunScript names a script of a package that CacheOnly mode can never run, or
// returns an empty event. prepared says whether npm would also have prepared it
// from source, as it does a git or directory dependency.
func unrunScript(pj *PackageJSON, has func(string) bool, prepared bool) (event, script string) {
	events := []string{"preinstall", "install", "postinstall"}
	if prepared {
		events = append(events, packEvents...)
	}
	for _, e := range events {
		if s := lifecycleScript(pj, e, has); s != "" {
			return e, s
		}
	}
	return "", ""
}
