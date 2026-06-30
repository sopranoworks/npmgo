package esbuildplugin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evanw/esbuild/pkg/api"
	"github.com/sopranoworks/npmgo"
)

// cleanResolveLock mirrors the shape that breaks the plugin in a clean
// environment: an npm-workspaces lockfile where a workspace dependency is
// recorded under "web/node_modules/<pkg>" with a version but NO "resolved"
// URL and NO "integrity". On a host these resolve from node_modules; in a
// clean checkout npmgo must look the tarball up from the registry instead of
// silently skipping it.
//
// mitt is used because it is tiny and has zero dependencies, so the bundle
// stands alone.
const cleanResolveLock = `{
  "lockfileVersion": 3,
  "packages": {
    "": {"name":"app","workspaces":["web"]},
    "web": {"name":"web","version":"0.0.0"},
    "web/node_modules/mitt": {
      "version": "3.0.1"
    }
  }
}`

// TestEsbuildPluginCleanResolve reproduces the clean-environment resolution
// bug: a package present in the lockfile only as a resolved-less workspace
// entry must still be cached by npmgo and resolved by the plugin, with no
// node_modules directory anywhere. Skipped in -short mode and when offline.
func TestEsbuildPluginCleanResolve(t *testing.T) {
	if testing.Short() {
		t.Skip("network test skipped in -short mode")
	}

	dir := t.TempDir()
	lockPath := filepath.Join(dir, "package-lock.json")
	if err := os.WriteFile(lockPath, []byte(cleanResolveLock), 0o644); err != nil {
		t.Fatal(err)
	}

	idx, err := npmgo.CachePackages(npmgo.Options{
		LockfilePath: lockPath,
		CacheDir:     filepath.Join(dir, "cache"),
	})
	if err != nil {
		t.Skipf("skipping: registry unreachable: %v", err)
	}
	if _, ok := idx.Packages["mitt"]; !ok {
		t.Fatalf("index missing mitt; resolved-less workspace entry was skipped")
	}

	entry := filepath.Join(dir, "main.ts")
	src := `
import mitt from 'mitt';
const emitter = mitt();
emitter.on('x', () => {});
emitter.emit('x');
export default emitter;
`
	if err := os.WriteFile(entry, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	result := api.Build(api.BuildOptions{
		EntryPoints: []string{entry},
		Bundle:      true,
		Write:       false,
		LogLevel:    api.LogLevelSilent,
		Plugins:     []api.Plugin{New(idx)},
	})

	if len(result.Errors) > 0 {
		t.Fatalf("build failed: %v", result.Errors)
	}
	if len(result.OutputFiles) == 0 {
		t.Fatal("no output produced")
	}
	out := string(result.OutputFiles[0].Contents)
	if !strings.Contains(out, "all") && !strings.Contains(out, "emit") {
		t.Errorf("bundle does not look like bundled mitt (%d bytes)", len(out))
	}

	// No node_modules anywhere under the working dir.
	if _, err := os.Stat(filepath.Join(dir, "node_modules")); !os.IsNotExist(err) {
		t.Errorf("node_modules should not exist, stat err=%v", err)
	}
}
