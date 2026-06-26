package npmgo

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestExtractPackageLayout(t *testing.T) {
	tarball := makeTarball(t, []tarEntry{
		{name: "package.json", body: `{"name":"react","version":"18.3.1"}`},
		{name: "index.js", body: "module.exports = {}"},
		{name: "lib/react.js", body: "// react"},
		{name: "bin/cli.js", body: "#!/usr/bin/env node", mode: 0o755},
	})

	dir := t.TempDir()
	target := filepath.Join(dir, "react")
	if err := extractPackage(tarball, target); err != nil {
		t.Fatalf("extract: %v", err)
	}

	// package/ prefix stripped, files in place.
	assertFile(t, filepath.Join(target, "package.json"), `{"name":"react","version":"18.3.1"}`)
	assertFile(t, filepath.Join(target, "index.js"), "module.exports = {}")
	assertFile(t, filepath.Join(target, "lib/react.js"), "// react")

	// Executable bit preserved on bin scripts.
	info, err := os.Stat(filepath.Join(target, "bin/cli.js"))
	if err != nil {
		t.Fatalf("stat bin: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		t.Errorf("bin/cli.js should be executable, mode=%v", info.Mode())
	}
}

func TestExtractScopedPackage(t *testing.T) {
	tarball := makeTarball(t, []tarEntry{
		{name: "package.json", body: `{"name":"@tanstack/react-query"}`},
		{name: "build/index.js", body: "// query"},
	})

	dir := t.TempDir()
	// Scoped packages install under @scope/name.
	target := filepath.Join(dir, "@tanstack", "react-query")
	if err := extractPackage(tarball, target); err != nil {
		t.Fatalf("extract: %v", err)
	}
	assertFile(t, filepath.Join(target, "package.json"), `{"name":"@tanstack/react-query"}`)
	assertFile(t, filepath.Join(target, "build/index.js"), "// query")
}

func TestExtractSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privilege on windows")
	}
	tarball := makeTarball(t, []tarEntry{
		{name: "package.json", body: "{}"},
		{name: "bin/link", linkname: "../actual.js"},
		{name: "actual.js", body: "// real"},
	})

	dir := t.TempDir()
	target := filepath.Join(dir, "pkg")
	if err := extractPackage(tarball, target); err != nil {
		t.Fatalf("extract: %v", err)
	}
	link, err := os.Readlink(filepath.Join(target, "bin/link"))
	if err != nil {
		t.Fatalf("readlink: %v", err)
	}
	if link != "../actual.js" {
		t.Errorf("symlink target = %q, want ../actual.js", link)
	}
}

func TestExtractRejectsTraversal(t *testing.T) {
	// A malicious tarball whose entry escapes the target dir must be rejected.
	tarball := makeTarball(t, []tarEntry{
		{name: "../../evil.js", body: "pwned"},
	})
	dir := t.TempDir()
	target := filepath.Join(dir, "pkg")
	if err := extractPackage(tarball, target); err == nil {
		t.Error("expected traversal entry to be rejected")
	}
}

func assertFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(got) != want {
		t.Errorf("%s = %q, want %q", path, got, want)
	}
}
