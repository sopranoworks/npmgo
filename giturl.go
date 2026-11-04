package npmgo

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
)

// defaultCodeloadURL is GitHub's tarball endpoint. A commit-pinned archive is
// served at <base>/<owner>/<repo>/tar.gz/<commit>. It is overridable on the
// client for testing.
const defaultCodeloadURL = "https://codeload.github.com"

// gitTimeout bounds one git dependency's fetch and archive. A fetch is a whole
// repository in the worst case, so it does not share the per-download timeout.
const gitTimeout = 5 * time.Minute

// isGitURL reports whether a lockfile "resolved" value is a git reference
// rather than an npm registry tarball URL. These carry no registry integrity and
// 404 if looked up on the registry.
func isGitURL(s string) bool {
	return strings.HasPrefix(s, "git+ssh://") ||
		strings.HasPrefix(s, "git+https://") ||
		strings.HasPrefix(s, "git+http://") ||
		strings.HasPrefix(s, "git+file://")
}

// gitRef is what a git+ URL pins: a repository, a commit in it, and optionally
// a subdirectory of that commit.
type gitRef struct {
	url    string // what git fetches from, without the "git+" and the fragment
	owner  string // GitHub coordinates; empty on any other host
	repo   string
	commit string
	subdir string // from "::path:<dir>" in the fragment; empty if the URL names none
}

// fullCommit matches a whole SHA-1 or SHA-256 object name. Nothing else pins a
// tree: a branch or a tag moves, and an abbreviated hash is resolved against
// whatever the repository holds on the day.
var fullCommit = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// scpHost matches the host of "ssh://git@host:owner/repo", a mix of the URL and
// scp forms that url.Parse reads as a bad port.
var scpHost = regexp.MustCompile(`^(ssh://[^/:]+):([^/0-9][^/]*/)`)

// parseGitURL reads a git+ URL such as
// "git+ssh://git@github.com/owner/repo.git#<commit>". The "#" fragment is
// required and holds the full commit, and may add "::path:<dir>" to name a
// subdirectory, as npm writes it. Anything that does not pin a commit is refused.
func parseGitURL(raw string) (gitRef, error) {
	if !isGitURL(raw) {
		return gitRef{}, fmt.Errorf("not a git URL: %q", raw)
	}

	body, fragment, ok := strings.Cut(strings.TrimPrefix(raw, "git+"), "#")
	if !ok || fragment == "" {
		return gitRef{}, fmt.Errorf("git URL %q has no commit fragment", raw)
	}
	ref := gitRef{url: scpHost.ReplaceAllString(body, "$1/$2")}
	for _, part := range strings.Split(fragment, "::") {
		if dir, ok := strings.CutPrefix(part, "path:"); ok {
			ref.subdir = normalizeTarPath(dir)
		} else {
			ref.commit = part
		}
	}
	if !fullCommit.MatchString(ref.commit) {
		return gitRef{}, fmt.Errorf("git URL %q does not pin a full commit hash", raw)
	}

	u, err := url.Parse(ref.url)
	if err != nil {
		return gitRef{}, fmt.Errorf("parse git URL %q: %w", raw, err)
	}
	p := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), ".git")
	if p == "" {
		return gitRef{}, fmt.Errorf("git URL %q names no repository", raw)
	}
	if strings.EqualFold(u.Hostname(), "github.com") {
		owner, repo, ok := strings.Cut(p, "/")
		if !ok || owner == "" || repo == "" {
			return gitRef{}, fmt.Errorf("git URL %q: cannot extract owner/repo from path %q", raw, u.Path)
		}
		ref.owner, ref.repo = owner, repo
	}
	return ref, nil
}

// codeloadURL builds the GitHub tarball URL for this ref against a base
// endpoint (defaultCodeloadURL in production).
func (g gitRef) codeloadURL(base string) string {
	return fmt.Sprintf("%s/%s/%s/tar.gz/%s", strings.TrimSuffix(base, "/"), g.owner, g.repo, g.commit)
}

// gitCacheKey derives a stable cache key for a git dependency without
// downloading it. The commit pins the tree, and the package name and subdirectory
// tell apart the packages of a monorepo, which share a commit but repack to
// different tarballs. The result is a valid SRI string so it slots into the
// normal integrity-keyed cache.
func gitCacheKey(commit, name, subdir string) string {
	sum := sha256.Sum256([]byte(commit + "\x00" + name + "\x00" + subdir))
	return "sha256-" + base64.StdEncoding.EncodeToString(sum[:])
}

// fetchGitTree returns a gzipped tar of the ref's commit. A public GitHub
// repository comes from codeload, which needs no git; anything else, and a
// repository codeload cannot serve because it is private, comes through git.
func (c *client) fetchGitTree(ref gitRef) ([]byte, error) {
	var codeloadErr error
	if ref.owner != "" {
		data, err := c.fetchRetry(ref.codeloadURL(c.codeloadBase))
		if err == nil {
			return data, nil
		}
		codeloadErr = err
	}
	data, err := gitArchive(ref)
	if err != nil && codeloadErr != nil {
		return nil, fmt.Errorf("%w (codeload: %v)", err, codeloadErr)
	}
	return data, err
}

// gitArchive fetches exactly the ref's commit with git and archives it. Git
// names objects by their content, so what it hands back is that commit. It uses
// the user's own git credentials, and never prompts for one.
func gitArchive(ref gitRef) ([]byte, error) {
	git, err := exec.LookPath("git")
	if err != nil {
		return nil, fmt.Errorf("fetch %s: git is not on PATH", ref.url)
	}
	dir, err := os.MkdirTemp("", "npmgo-git-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)

	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()
	run := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, git, args...)
		cmd.Dir = dir
		cmd.Env = gitEnv()
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
		}
		return out, nil
	}

	if _, err := run("init", "-q", "--bare"); err != nil {
		return nil, err
	}
	// Not every server lets a client ask for a commit by hash; fetching all its
	// refs finds the commit there, if any ref still reaches it.
	if _, err := run("fetch", "-q", "--depth=1", "--", ref.url, ref.commit); err != nil {
		if _, err := run("fetch", "-q", "--", ref.url, "+refs/*:refs/npmgo/*"); err != nil {
			return nil, fmt.Errorf("fetch %s: %w", ref.url, err)
		}
	}
	if _, err := run("cat-file", "-e", ref.commit+"^{commit}"); err != nil {
		return nil, fmt.Errorf("commit %s is not in %s", ref.commit, ref.url)
	}
	return run("archive", "--format=tar.gz", "--prefix=repo/", ref.commit)
}

// gitEnv makes git fail rather than wait for a credential nobody can type, and
// keeps it to the transports a git+ URL names. A setting of the user's stands.
func gitEnv() []string {
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if os.Getenv("GIT_SSH_COMMAND") == "" {
		env = append(env, "GIT_SSH_COMMAND=ssh -oBatchMode=yes")
	}
	if os.Getenv("GIT_ALLOW_PROTOCOL") == "" {
		env = append(env, "GIT_ALLOW_PROTOCOL=ssh:https:http:file")
	}
	return env
}

// repackGitSubdir turns a repository tarball into a standard npm tarball for a
// single package. Archives wrap everything in one directory; this strips that
// wrapper, takes the subdirectory the ref names or else the one whose
// package.json "name" matches wantName (the whole repo for a single-package
// repo), and repacks that subtree under the conventional "package/" prefix so a
// TarballReader can consume it.
//
// git archive records the commit in the tar's global header, and an archive that
// says it is some other commit is refused.
func repackGitSubdir(repoTarball []byte, wantName string, ref gitRef) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(repoTarball))
	if err != nil {
		return nil, fmt.Errorf("gzip: %w", err)
	}
	defer gz.Close()

	// Index the archive by repo-relative path (wrapper directory stripped).
	files := make(map[string][]byte)
	modes := make(map[string]int64)
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("tar: %w", err)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			if got := hdr.PAXRecords["comment"]; got != "" && got != ref.commit {
				return nil, fmt.Errorf("archive is of commit %s, not %s", got, ref.commit)
			}
			continue
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}
		rel := stripPackagePrefix(hdr.Name)
		if rel == "" {
			continue
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", rel, err)
		}
		files[rel] = data
		modes[rel] = hdr.Mode
	}

	subdir := ref.subdir
	if subdir == "" {
		subdir, err = findPackageDir(files, wantName)
		if err != nil {
			return nil, err
		}
	} else if _, ok := files[path.Join(subdir, "package.json")]; !ok {
		return nil, fmt.Errorf("no package.json at %q in commit %s", subdir, ref.commit)
	}

	// Collect every file under the chosen subdirectory, re-rooting each path so
	// the package's own package.json sits at the tarball root.
	prefix := ""
	if subdir != "." {
		prefix = subdir + "/"
	}
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, rel := range sortedKeys(files) {
		if prefix != "" && !strings.HasPrefix(rel, prefix) {
			continue
		}
		inner := strings.TrimPrefix(rel, prefix)
		body := files[rel]
		hdr := &tar.Header{
			Name:     "package/" + inner,
			Typeflag: tar.TypeReg,
			Mode:     int64(fileMode(modes[rel])),
			Size:     int64(len(body)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, fmt.Errorf("write header %s: %w", inner, err)
		}
		if _, err := tw.Write(body); err != nil {
			return nil, fmt.Errorf("write body %s: %w", inner, err)
		}
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("close tar: %w", err)
	}
	if err := gw.Close(); err != nil {
		return nil, fmt.Errorf("close gzip: %w", err)
	}
	return buf.Bytes(), nil
}

// findPackageDir returns the repo-relative directory (".", or a nested path)
// of the package.json whose "name" matches wantName. When nothing matches but
// a root package.json exists, the root is used — covering single-package repos
// whose lockfile entry omits an explicit name.
func findPackageDir(files map[string][]byte, wantName string) (string, error) {
	rootExists := false
	for _, rel := range sortedKeys(files) {
		if path.Base(rel) != "package.json" {
			continue
		}
		dir := path.Dir(rel)
		if dir == "." {
			rootExists = true
		}
		var pj struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(files[rel], &pj) != nil {
			continue
		}
		if wantName != "" && pj.Name == wantName {
			return dir, nil
		}
	}
	if rootExists {
		return ".", nil
	}
	return "", fmt.Errorf("no package.json matching name %q found in repository tarball", wantName)
}

// sortedKeys returns the map keys sorted, for deterministic tar output.
func sortedKeys(m map[string][]byte) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
