package npmgo

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// makeRepoTarball builds a GitHub-style repository archive: every path is
// nested under a "<repo>-<commit>/" wrapper directory, mirroring what
// codeload.github.com serves for a commit-pinned tar.gz.
func makeRepoTarball(t *testing.T, wrapper string, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		hdr := &tar.Header{
			Name:     wrapper + "/" + name,
			Typeflag: tar.TypeReg,
			Mode:     0o644,
			Size:     int64(len(body)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write header %s: %v", name, err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatalf("write body %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

func TestParseGitURL(t *testing.T) {
	cases := []struct {
		raw                 string
		owner, repo, commit string
	}{
		{"git+ssh://git@github.com/sopranoworks/shoka.git#aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "sopranoworks", "shoka", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{"git+https://github.com/sopranoworks/shoka.git#dddddddddddddddddddddddddddddddddddddddd", "sopranoworks", "shoka", "dddddddddddddddddddddddddddddddddddddddd"},
		{"git+https://github.com/owner/repo#cccccccccccccccccccccccccccccccccccccccc", "owner", "repo", "cccccccccccccccccccccccccccccccccccccccc"},
	}
	for _, tc := range cases {
		g, err := parseGitURL(tc.raw)
		if err != nil {
			t.Errorf("parseGitURL(%q) error: %v", tc.raw, err)
			continue
		}
		if g.owner != tc.owner || g.repo != tc.repo || g.commit != tc.commit {
			t.Errorf("parseGitURL(%q) = %+v, want {%s %s %s}", tc.raw, g, tc.owner, tc.repo, tc.commit)
		}
	}

	bad := []string{
		"https://registry.npmjs.org/react/-/react-18.0.0.tgz",                // not a git URL
		"git+ssh://git@github.com/owner/repo.git",                            // no commit fragment
		"git+https://gitlab.com/owner/repo.git#abc",                          // abbreviated hash
		"git+https://gitlab.com/owner/repo.git#main",                         // moving ref
		"git+https://gitlab.com/owner/repo.git#semver:^1.0.0",                // moving ref
		"git+ssh://git@github.com/#aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", // no owner/repo
	}
	for _, raw := range bad {
		if _, err := parseGitURL(raw); err == nil {
			t.Errorf("parseGitURL(%q) expected error, got nil", raw)
		}
	}
}

func TestGitCacheKeyDistinguishesSubpackages(t *testing.T) {
	// Same commit, different package names must not collide in the cache.
	a := gitCacheKey("abc123", "@shoka/web-core", "")
	b := gitCacheKey("abc123", "@shoka/web-ui", "")
	if a == b {
		t.Error("cache key collision for distinct package names on the same commit")
	}
	if a != gitCacheKey("abc123", "@shoka/web-core", "") {
		t.Error("cache key is not stable for the same inputs")
	}
}

// TestEnsureCachedGitMonorepoSubdir covers a git dependency whose package lives
// in a monorepo subdirectory: the repacked tarball must contain only that
// subpackage, re-rooted so its package.json sits at the top.
func TestEnsureCachedGitMonorepoSubdir(t *testing.T) {
	const commit = "1111111111111111111111111111111111111111"
	repo := makeRepoTarball(t, "shoka-"+commit, map[string]string{
		"package.json":                   `{"name":"shoka-monorepo","version":"0.0.0","private":true}`,
		"packages/web-core/package.json": `{"name":"@shoka/web-core","version":"1.0.0-rc2","main":"index.js"}`,
		"packages/web-core/index.js":     "module.exports = 'web-core'",
		"packages/web-ui/package.json":   `{"name":"@shoka/web-ui","version":"1.0.0"}`,
		"packages/web-ui/index.js":       "module.exports = 'web-ui'",
		"README.md":                      "root readme",
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(repo)
	}))
	defer srv.Close()

	c := newClient(RegistryConfig{}, 5*time.Second)
	c.codeloadBase = srv.URL
	ca := newCache(t.TempDir())

	p := Package{
		Path:     "node_modules/@shoka/web-core",
		Name:     "@shoka/web-core",
		Version:  "1.0.0-rc2",
		Resolved: "git+ssh://git@github.com/sopranoworks/shoka.git#" + commit,
	}

	tpath, st, err := ensureCached(c, ca, p)
	if err != nil {
		t.Fatalf("ensureCached: %v", err)
	}
	if st != statusDownloaded {
		t.Errorf("status = %v, want statusDownloaded", st)
	}

	r, err := OpenTarball(tpath)
	if err != nil {
		t.Fatalf("open repacked tarball: %v", err)
	}
	// The subpackage's package.json is re-rooted to the top.
	pj, err := r.ReadPackageJSON()
	if err != nil {
		t.Fatalf("read package.json: %v", err)
	}
	if pj.Name != "@shoka/web-core" {
		t.Errorf("repacked package name = %q, want @shoka/web-core", pj.Name)
	}
	if !r.has("index.js") {
		t.Error("repacked tarball missing index.js")
	}
	// Sibling package and root-only files must not leak in.
	if r.has("packages/web-ui/index.js") || r.has("README.md") {
		t.Errorf("repacked tarball leaked foreign files: %v", r.List())
	}

	// A second call is a pure cache hit (no download needed).
	_, st2, err := ensureCached(c, ca, p)
	if err != nil {
		t.Fatalf("second ensureCached: %v", err)
	}
	if st2 != statusCached {
		t.Errorf("second call status = %v, want statusCached", st2)
	}
}

// TestEnsureCachedGitRootPackage covers a single-package repo: the whole
// repository is the package, so the root package.json is used.
func TestEnsureCachedGitRootPackage(t *testing.T) {
	const commit = "2222222222222222222222222222222222222222"
	repo := makeRepoTarball(t, "widget-"+commit, map[string]string{
		"package.json": `{"name":"widget","version":"3.1.0","main":"lib/index.js"}`,
		"lib/index.js": "module.exports = 'widget'",
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(repo)
	}))
	defer srv.Close()

	c := newClient(RegistryConfig{}, 5*time.Second)
	c.codeloadBase = srv.URL
	ca := newCache(t.TempDir())

	p := Package{
		Path:     "node_modules/widget",
		Name:     "widget",
		Version:  "3.1.0",
		Resolved: "git+https://github.com/acme/widget.git#" + commit,
	}

	tpath, st, err := ensureCached(c, ca, p)
	if err != nil {
		t.Fatalf("ensureCached: %v", err)
	}
	if st != statusDownloaded {
		t.Errorf("status = %v, want statusDownloaded", st)
	}
	r, err := OpenTarball(tpath)
	if err != nil {
		t.Fatalf("open repacked tarball: %v", err)
	}
	if !r.has("package.json") || !r.has("lib/index.js") {
		t.Errorf("root package repack missing files: %v", r.List())
	}
}

// TestEnsureCachedGitInvalidURL covers error handling for a malformed git URL.
func TestEnsureCachedGitInvalidURL(t *testing.T) {
	c := newClient(RegistryConfig{}, 5*time.Second)
	ca := newCache(t.TempDir())
	p := Package{
		Path:     "node_modules/broken",
		Name:     "broken",
		Resolved: "git+ssh://git@github.com/acme/broken.git", // no commit fragment
	}
	if _, _, err := ensureCached(c, ca, p); err == nil {
		t.Fatal("expected error for git URL without a commit fragment")
	}
}
