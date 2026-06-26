package npmgo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// realLock pins two tiny real packages with their published sha512 hashes.
const realLock = `{
  "lockfileVersion": 3,
  "packages": {
    "": {"name":"smoke"},
    "node_modules/is-number": {
      "version": "7.0.0",
      "resolved": "https://registry.npmjs.org/is-number/-/is-number-7.0.0.tgz",
      "integrity": "sha512-41Cifkg6e8TylSpdtTpeLVMqvSBEVzTttHvERD741+pnZ8ANv0004MRL43QKPDlK9cGvNp6NZWZUBlbGXYxxng=="
    },
    "node_modules/is-odd": {
      "version": "3.0.1",
      "resolved": "https://registry.npmjs.org/is-odd/-/is-odd-3.0.1.tgz",
      "integrity": "sha512-CQpnWPrDwmP1+SMHXZhtLtJv90yiyVfluGsX5iNCVkrhQtU3TQHsUWPG9wkdk9Lgd5yNpAg9jQEo90CBaXgWMA=="
    }
  }
}`

// TestRealRegistryCacheLifecycle exercises the full cache lifecycle against
// the live npm registry: download → cache → skip. It is skipped in -short
// mode and when the network is unavailable.
func TestRealRegistryCacheLifecycle(t *testing.T) {
	if testing.Short() {
		t.Skip("network test skipped in -short mode")
	}

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	target := filepath.Join(dir, "node_modules")
	lockPath := writeLockfile(t, dir, realLock)

	newInstall := func() (string, error) {
		sink := &logSink{}
		err := Install(Options{
			LockfilePath: lockPath,
			TargetDir:    target,
			CacheDir:     cacheDir, // default registry (npmjs.org)
			Logf:         sink.logf,
		})
		return sink.joined(), err
	}

	// 1. First install: both packages downloaded.
	out, err := newInstall()
	if err != nil {
		t.Skipf("skipping: registry unreachable: %v", err)
	}
	if !strings.Contains(out, "2 downloaded") {
		t.Errorf("first install should download both:\n%s", out)
	}

	// 2. Drop node_modules, keep cache: both served from cache, no download.
	if err := os.RemoveAll(target); err != nil {
		t.Fatal(err)
	}
	out, err = newInstall()
	if err != nil {
		t.Fatalf("cached install: %v", err)
	}
	if !strings.Contains(out, "2 cached, 0 downloaded") {
		t.Errorf("second install should be fully cached:\n%s", out)
	}

	// 3. Tree intact: everything skipped by the version check.
	out, err = newInstall()
	if err != nil {
		t.Fatalf("skip install: %v", err)
	}
	if !strings.Contains(out, "2 already installed") {
		t.Errorf("third install should skip everything:\n%s", out)
	}
}
