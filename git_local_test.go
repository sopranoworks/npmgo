package npmgo

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// localRepo is a git repository on disk, with commits made by the test.
type localRepo struct {
	t   *testing.T
	dir string
}

func (r localRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = r.dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test")
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit writes files and returns the new commit's hash.
func (r localRepo) commit(files map[string]string) string {
	r.t.Helper()
	for name, body := range files {
		writeAt(r.t, filepath.Join(r.dir, name), body)
	}
	r.git("add", ".")
	r.git("commit", "-q", "-m", "c")
	return r.git("rev-parse", "HEAD")
}

func (r localRepo) url() string { return "file://" + r.dir }

func newLocalRepo(t *testing.T) localRepo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	r := localRepo{t: t, dir: filepath.Join(t.TempDir(), "repo.git")}
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	r.git("init", "-q", "-b", "main")
	return r
}

func pkgFiles(body string) map[string]string {
	return map[string]string{
		"package.json": `{"name":"gitdep","version":"1.0.0","main":"index.js"}`,
		"index.js":     body,
	}
}

func gitLock(resolved string) string {
	return fmt.Sprintf(`"node_modules/gitdep": {"version":"1.0.0","resolved":%q}`, resolved)
}

func readInstalled(t *testing.T, lp localProject) string {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(lp.target(), "gitdep", "index.js"))
	if err != nil {
		t.Fatal(err)
	}
	return string(got)
}

func readIndexed(t *testing.T, idx *PackageIndex) string {
	t.Helper()
	r, err := idx.Reader("gitdep")
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.ReadFile("index.js")
	if err != nil {
		t.Fatal(err)
	}
	return string(got)
}

// rewriteGit makes git treat from as to, for this test, so that a git+ssh or
// git+https URL reaches a local repository.
func rewriteGit(t *testing.T, to, from string) {
	t.Helper()
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+to+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", from)
}

// The commit in the lock is installed, not the branch's newer head.
func TestGitInstallsTheLockedCommit(t *testing.T) {
	repo := newLocalRepo(t)
	locked := repo.commit(pkgFiles("locked"))
	repo.commit(pkgFiles("newer"))

	lp := newLocalProject(t)
	lp.writeLock(t, gitLock("git+"+repo.url()+"#"+locked))
	if err := Install(lp.options()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if got := readInstalled(t, lp); got != "locked" {
		t.Errorf("installed %q", got)
	}
	idx, err := CachePackages(lp.options())
	if err != nil {
		t.Fatalf("CachePackages: %v", err)
	}
	if got := readIndexed(t, idx); got != "locked" {
		t.Errorf("indexed %q", got)
	}
}

func TestGitSSHAndHTTPSForms(t *testing.T) {
	for _, base := range []string{"ssh://git@git.example.test/o/r.git", "https://git.example.test/o/r.git"} {
		t.Run(base, func(t *testing.T) {
			repo := newLocalRepo(t)
			commit := repo.commit(pkgFiles("over-" + base[:3]))
			rewriteGit(t, repo.url(), base)

			lp := newLocalProject(t)
			lp.writeLock(t, gitLock("git+"+base+"#"+commit))
			if err := Install(lp.options()); err != nil {
				t.Fatalf("Install: %v", err)
			}
			if got := readInstalled(t, lp); got != "over-"+base[:3] {
				t.Errorf("installed %q", got)
			}
		})
	}
}

func TestGitMonorepoSubdirectory(t *testing.T) {
	repo := newLocalRepo(t)
	commit := repo.commit(map[string]string{
		"package.json":            `{"name":"root","version":"0.0.0"}`,
		"packages/a/package.json": `{"name":"not-the-install-name","version":"1.0.0","main":"index.js"}`,
		"packages/a/index.js":     "from-subdir",
		"packages/b/package.json": `{"name":"gitdep","version":"1.0.0","main":"index.js"}`,
		"packages/b/index.js":     "from-name-match",
	})

	lp := newLocalProject(t)
	lp.writeLock(t, gitLock("git+"+repo.url()+"#"+commit+"::path:packages/a"))
	if err := Install(lp.options()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if got := readInstalled(t, lp); got != "from-subdir" {
		t.Errorf("with a path: %q", got)
	}

	lp = newLocalProject(t)
	lp.writeLock(t, gitLock("git+"+repo.url()+"#"+commit))
	if err := Install(lp.options()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if got := readInstalled(t, lp); got != "from-name-match" {
		t.Errorf("without a path: %q", got)
	}
}

// The second run needs nothing but the cache, and the key is the commit: the
// repository can be gone.
func TestGitCachedByCommit(t *testing.T) {
	repo := newLocalRepo(t)
	commit := repo.commit(pkgFiles("cached"))
	lp := newLocalProject(t)
	lp.writeLock(t, gitLock("git+"+repo.url()+"#"+commit))
	if err := Install(lp.options()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := os.RemoveAll(repo.dir); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(lp.target()); err != nil {
		t.Fatal(err)
	}
	if err := Install(lp.options()); err != nil {
		t.Fatalf("Install from the cache: %v", err)
	}
	if got := readInstalled(t, lp); got != "cached" {
		t.Errorf("installed %q", got)
	}
}

// A lock moved to a new commit of the same version must replace what is there.
func TestGitNewCommitSameVersionReplacesInstall(t *testing.T) {
	repo := newLocalRepo(t)
	first := repo.commit(pkgFiles("first"))
	second := repo.commit(pkgFiles("second"))
	lp := newLocalProject(t)
	lp.writeLock(t, gitLock("git+"+repo.url()+"#"+first))
	if err := Install(lp.options()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	lp.writeLock(t, gitLock("git+"+repo.url()+"#"+second))
	if err := Install(lp.options()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if got := readInstalled(t, lp); got != "second" {
		t.Errorf("installed %q", got)
	}
}

func TestGitFailuresNameTheEntry(t *testing.T) {
	repo := newLocalRepo(t)
	commit := repo.commit(pkgFiles("x"))
	absent := strings.Repeat("0", 40)

	cases := []struct{ name, resolved, reason string }{
		{"branch", "git+" + repo.url() + "#main", "full commit"},
		{"abbreviated hash", "git+" + repo.url() + "#" + commit[:7], "full commit"},
		{"semver range", "git+" + repo.url() + "#semver:^1.0.0", "full commit"},
		{"no commit", "git+" + repo.url(), "no commit"},
		{"unreachable repository", "git+file:///nonexistent/repo.git#" + commit, "/nonexistent/repo.git"},
		{"commit not in the repository", "git+" + repo.url() + "#" + absent, absent},
		{"path not in the commit", "git+" + repo.url() + "#" + commit + "::path:packages/none", "packages/none"},
	}
	for _, tc := range cases {
		modes := map[string]func(Options) error{
			"Install":       Install,
			"CachePackages": func(o Options) error { _, err := CachePackages(o); return err },
		}
		for mode, run := range modes {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				lp := newLocalProject(t)
				lp.writeLock(t, gitLock(tc.resolved))
				err := run(lp.options())
				if err == nil {
					t.Fatal("no error")
				}
				if !strings.Contains(err.Error(), "node_modules/gitdep") || !strings.Contains(err.Error(), tc.reason) {
					t.Errorf("err = %v, want it to name node_modules/gitdep and say %q", err, tc.reason)
				}
			})
		}
	}
}

func TestGitNotOnPathFailsByName(t *testing.T) {
	lp := newLocalProject(t)
	lp.writeLock(t, gitLock("git+ssh://git@git.example.test/o/r.git#"+strings.Repeat("a", 40)))
	t.Setenv("PATH", "")
	err := Install(lp.options())
	if err == nil || !strings.Contains(err.Error(), "node_modules/gitdep") || !strings.Contains(err.Error(), "git is not on PATH") {
		t.Fatalf("err = %v", err)
	}
}

func TestGitRefusesPrompting(t *testing.T) {
	env := strings.Join(gitEnv(), "\n")
	for _, want := range []string{"GIT_TERMINAL_PROMPT=0", "BatchMode=yes", "GIT_ALLOW_PROTOCOL=ssh:https:http:file"} {
		if !strings.Contains(env, want) {
			t.Errorf("env lacks %s", want)
		}
	}
}

// A private GitHub repository: codeload refuses it, and git, with the user's
// credentials, reaches it.
func TestGitHubFallsBackToGit(t *testing.T) {
	repo := newLocalRepo(t)
	commit := repo.commit(pkgFiles("private"))
	rewriteGit(t, repo.url(), "ssh://git@github.com/acme/private.git")

	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	c := newClient(RegistryConfig{URL: deadRegistry}, 0)
	c.codeloadBase = srv.URL

	tpath, _, err := ensureCached(c, newCache(t.TempDir()), Package{
		Path:     "node_modules/gitdep",
		Resolved: "git+ssh://git@github.com/acme/private.git#" + commit,
	})
	if err != nil {
		t.Fatalf("ensureCached: %v", err)
	}
	r, err := OpenTarball(tpath)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := r.ReadFile("index.js"); string(got) != "private" {
		t.Errorf("index.js = %q", got)
	}
}

// An archive that says it is another commit is not the commit in the lock.
func TestGitArchiveOfAnotherCommitRefused(t *testing.T) {
	want, other := strings.Repeat("1", 40), strings.Repeat("2", 40)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, Name: "pax_global_header",
		PAXRecords: map[string]string{"comment": other}, Format: tar.FormatPAX}); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	gz.Close()

	_, err := repackGitSubdir(buf.Bytes(), "x", gitRef{commit: want})
	if err == nil || !strings.Contains(err.Error(), other) {
		t.Fatalf("err = %v", err)
	}
}

// A script a git dependency ships must stay runnable through the repack.
func TestGitKeepsExecutableBit(t *testing.T) {
	repo := newLocalRepo(t)
	writeAt(t, filepath.Join(repo.dir, "run.sh"), "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(repo.dir, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	commit := repo.commit(pkgFiles("x"))
	lp := newLocalProject(t)
	lp.writeLock(t, gitLock("git+"+repo.url()+"#"+commit))
	if err := Install(lp.options()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	info, err := os.Stat(filepath.Join(lp.target(), "gitdep", "run.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o100 == 0 {
		t.Errorf("mode = %s", strconv.FormatUint(uint64(info.Mode().Perm()), 8))
	}
}

func TestParseGitURLForms(t *testing.T) {
	h := strings.Repeat("a", 40)
	cases := []struct{ raw, url, owner, subdir string }{
		{"git+ssh://git@gitlab.example.test/o/r.git#" + h, "ssh://git@gitlab.example.test/o/r.git", "", ""},
		{"git+ssh://git@github.com:o/r.git#" + h, "ssh://git@github.com/o/r.git", "o", ""},
		{"git+ssh://git@host.test:2222/o/r.git#" + h, "ssh://git@host.test:2222/o/r.git", "", ""},
		{"git+https://github.com/o/r.git#" + h + "::path:packages/a", "https://github.com/o/r.git", "o", "packages/a"},
		{"git+https://github.com/o/r.git#path:../../x::" + h, "https://github.com/o/r.git", "o", "x"},
	}
	for _, tc := range cases {
		g, err := parseGitURL(tc.raw)
		if err != nil {
			t.Errorf("%s: %v", tc.raw, err)
			continue
		}
		if g.url != tc.url || g.owner != tc.owner || g.subdir != tc.subdir || g.commit != h {
			t.Errorf("%s = %+v", tc.raw, g)
		}
	}
}
