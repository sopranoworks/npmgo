package esbuildplugin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evanw/esbuild/pkg/api"
	"github.com/sopranoworks/npmgo"
)

// realReactLock pins react/react-dom/scheduler with their published hashes.
// (react-dom requires scheduler; all three reference process.env.NODE_ENV,
// which is provided via Define rather than a runtime dependency.)
const realReactLock = `{
  "lockfileVersion": 3,
  "packages": {
    "": {"name":"app"},
    "node_modules/react": {
      "version": "18.3.1",
      "resolved": "https://registry.npmjs.org/react/-/react-18.3.1.tgz",
      "integrity": "sha512-wS+hAgJShR0KhEvPJArfuPVN1+Hz1t0Y6n5jLrGQbkb4urgPE/0Rve+1kMB1v/oWgHgm4WIcV+i7F2pTVj+2iQ=="
    },
    "node_modules/react-dom": {
      "version": "18.3.1",
      "resolved": "https://registry.npmjs.org/react-dom/-/react-dom-18.3.1.tgz",
      "integrity": "sha512-5m4nQKp+rZRb09LNH59GM4BxTh9251/ylbKIbpe7TpGxfJ+9kv6BLkLBXIjjspbgbnIBNqlI23tRnTWT0snUIw=="
    },
    "node_modules/scheduler": {
      "version": "0.23.2",
      "resolved": "https://registry.npmjs.org/scheduler/-/scheduler-0.23.2.tgz",
      "integrity": "sha512-UOShsPwz7NrMUqhR6t0hWjFduvOzbtv7toDH1/hIrfRNIDBnnBWd0CwJTGvTpngVlmwGCdP9/Zl/tVrDqcuYzQ=="
    }
  }
}`

// TestRealReactBuild downloads the real react/react-dom into npmgo's cache,
// then bundles a minimal React app entirely from the tarball cache — no
// node_modules on disk. Skipped in -short mode and when offline.
func TestRealReactBuild(t *testing.T) {
	if testing.Short() {
		t.Skip("network test skipped in -short mode")
	}

	dir := t.TempDir()
	lockPath := filepath.Join(dir, "package-lock.json")
	if err := os.WriteFile(lockPath, []byte(realReactLock), 0o644); err != nil {
		t.Fatal(err)
	}

	idx, err := npmgo.CachePackages(npmgo.Options{
		LockfilePath: lockPath,
		CacheDir:     filepath.Join(dir, "cache"), // default registry (npmjs.org)
	})
	if err != nil {
		t.Skipf("skipping: registry unreachable: %v", err)
	}
	for _, name := range []string{"react", "react-dom", "scheduler"} {
		if _, ok := idx.Packages[name]; !ok {
			t.Fatalf("index missing %s", name)
		}
	}

	entry := filepath.Join(dir, "main.tsx")
	src := `
import React from 'react';
import { createRoot } from 'react-dom/client';
const App = () => <div>Hello</div>;
const el = document.getElementById('root');
createRoot(el!).render(<App />);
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
		Define:      map[string]string{"process.env.NODE_ENV": `"production"`},
	})

	if len(result.Errors) > 0 {
		t.Fatalf("build failed: %v", result.Errors)
	}
	if len(result.OutputFiles) == 0 {
		t.Fatal("no output produced")
	}
	out := string(result.OutputFiles[0].Contents)
	// A real React bundle is substantial and contains recognizable internals.
	if len(out) < 5000 {
		t.Errorf("bundle suspiciously small (%d bytes)", len(out))
	}
	if !strings.Contains(out, "createRoot") && !strings.Contains(out, "react.dev") {
		t.Errorf("bundle does not look like bundled React (%d bytes)", len(out))
	}

	// No node_modules anywhere under the working dir.
	if _, err := os.Stat(filepath.Join(dir, "node_modules")); !os.IsNotExist(err) {
		t.Errorf("node_modules should not exist, stat err=%v", err)
	}
}
