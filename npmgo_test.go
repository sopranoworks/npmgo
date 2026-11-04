package npmgo

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// fakeRegistry serves synthetic tarballs and returns a lockfile (as bytes)
// whose resolved URLs point back at the server.
func fakeRegistry(t *testing.T) (*httptest.Server, map[string][]byte) {
	t.Helper()
	tarballs := map[string][]byte{
		"is-odd":    makeTarball(t, []tarEntry{{name: "package.json", body: `{"name":"is-odd","version":"3.0.1"}`}, {name: "index.js", body: "module.exports = n => !!(n % 2)"}}),
		"is-number": makeTarball(t, []tarEntry{{name: "package.json", body: `{"name":"is-number","version":"7.0.0"}`}, {name: "index.js", body: "module.exports = n => typeof n === 'number'"}}),
		"example":   makeTarball(t, []tarEntry{{name: "package.json", body: `{"name":"@scoped/example"}`}, {name: "build/index.js", body: "// scoped"}}),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for key, body := range tarballs {
			if r.URL.Path == "/"+key+".tgz" {
				w.Write(body)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return srv, tarballs
}

func writeLockfile(t *testing.T, dir string, body string) string {
	t.Helper()
	path := filepath.Join(dir, "package-lock.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write lockfile: %v", err)
	}
	return path
}

func TestInstallEndToEnd(t *testing.T) {
	srv, tb := fakeRegistry(t)
	dir := t.TempDir()

	lock := fmt.Sprintf(`{
		"lockfileVersion": 3,
		"packages": {
			"": {"name":"app"},
			"node_modules/is-odd": {
				"version":"3.0.1",
				"resolved":"%s/is-odd.tgz",
				"integrity":"%s",
				"dependencies":{"is-number":"^7.0.0"}
			},
			"node_modules/is-number": {
				"version":"7.0.0",
				"resolved":"%s/is-number.tgz",
				"integrity":"%s"
			},
			"node_modules/@scoped/example": {
				"version":"1.2.3",
				"resolved":"%s/example.tgz",
				"integrity":"%s"
			}
		}
	}`,
		srv.URL, sri(tb["is-odd"]),
		srv.URL, sri(tb["is-number"]),
		srv.URL, sri(tb["example"]))

	lockPath := writeLockfile(t, dir, lock)
	target := filepath.Join(dir, "node_modules")

	err := Install(Options{
		LockfilePath: lockPath,
		TargetDir:    target,
		Registry:     srv.URL,
		CacheDir:     t.TempDir(),
		Concurrency:  4,
	})
	if err != nil {
		t.Fatalf("install: %v", err)
	}

	assertFile(t, filepath.Join(target, "is-odd/package.json"), `{"name":"is-odd","version":"3.0.1"}`)
	assertFile(t, filepath.Join(target, "is-number/index.js"), "module.exports = n => typeof n === 'number'")
	// Scoped package lands under @scoped/example.
	assertFile(t, filepath.Join(target, "@scoped/example/build/index.js"), "// scoped")
}

func TestInstallProductionSkipsDev(t *testing.T) {
	srv, tb := fakeRegistry(t)
	dir := t.TempDir()

	lock := fmt.Sprintf(`{
		"lockfileVersion": 3,
		"packages": {
			"": {"name":"app"},
			"node_modules/is-odd": {
				"version":"3.0.1",
				"resolved":"%s/is-odd.tgz",
				"integrity":"%s"
			},
			"node_modules/is-number": {
				"version":"7.0.0",
				"resolved":"%s/is-number.tgz",
				"integrity":"%s",
				"dev": true
			}
		}
	}`,
		srv.URL, sri(tb["is-odd"]),
		srv.URL, sri(tb["is-number"]))

	lockPath := writeLockfile(t, dir, lock)
	target := filepath.Join(dir, "node_modules")

	if err := Install(Options{
		LockfilePath: lockPath,
		TargetDir:    target,
		Registry:     srv.URL,
		CacheDir:     t.TempDir(),
		Production:   true,
	}); err != nil {
		t.Fatalf("install: %v", err)
	}

	if _, err := os.Stat(filepath.Join(target, "is-odd/package.json")); err != nil {
		t.Errorf("production dep is-odd should be installed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "is-number")); !os.IsNotExist(err) {
		t.Errorf("dev dep is-number should be skipped under --production, stat err=%v", err)
	}
}

func TestInstallOptionalFailureTolerated(t *testing.T) {
	srv, tb := fakeRegistry(t)
	dir := t.TempDir()

	// The optional package points at a 404; the install must still succeed.
	lock := fmt.Sprintf(`{
		"lockfileVersion": 3,
		"packages": {
			"": {"name":"app"},
			"node_modules/is-odd": {
				"version":"3.0.1",
				"resolved":"%s/is-odd.tgz",
				"integrity":"%s"
			},
			"node_modules/missing": {
				"version":"1.0.0",
				"resolved":"%s/does-not-exist.tgz",
				"integrity":"sha512-AAAA",
				"optional": true
			}
		}
	}`,
		srv.URL, sri(tb["is-odd"]), srv.URL)

	lockPath := writeLockfile(t, dir, lock)
	target := filepath.Join(dir, "node_modules")

	if err := Install(Options{
		LockfilePath: lockPath,
		TargetDir:    target,
		Registry:     srv.URL,
		CacheDir:     t.TempDir(),
	}); err != nil {
		t.Fatalf("optional failure should be tolerated, got: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "is-odd/package.json")); err != nil {
		t.Errorf("is-odd should be installed: %v", err)
	}
}

func TestInstallRequiredFailureAborts(t *testing.T) {
	srv, tb := fakeRegistry(t)
	dir := t.TempDir()

	lock := fmt.Sprintf(`{
		"lockfileVersion": 3,
		"packages": {
			"": {"name":"app"},
			"node_modules/is-odd": {
				"version":"3.0.1",
				"resolved":"%s/is-odd.tgz",
				"integrity":"%s"
			},
			"node_modules/broken": {
				"version":"1.0.0",
				"resolved":"%s/does-not-exist.tgz",
				"integrity":"sha512-AAAA"
			}
		}
	}`,
		srv.URL, sri(tb["is-odd"]), srv.URL)

	lockPath := writeLockfile(t, dir, lock)
	target := filepath.Join(dir, "node_modules")

	if err := Install(Options{
		LockfilePath: lockPath,
		TargetDir:    target,
		Registry:     srv.URL,
		CacheDir:     t.TempDir(),
	}); err == nil {
		t.Fatal("required package failure should abort install")
	}
}

func TestInstallTargetMapping(t *testing.T) {
	// Nested node_modules paths map correctly onto a custom target dir.
	got := installTarget(".", "node_modules", "node_modules/a/node_modules/b")
	want := filepath.Join("node_modules", "a", "node_modules", "b")
	if got != want {
		t.Errorf("installTarget = %q, want %q", got, want)
	}
	if got := installTarget(".", "vendor", "node_modules/react"); got != filepath.Join("vendor", "react") {
		t.Errorf("custom target mapping = %q", got)
	}
}
