package npmgo

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// oneVersionRegistry serves one package's version manifest and tarball, counting
// manifest lookups.
func oneVersionRegistry(t *testing.T, name, version string, tarball []byte) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var lookups atomic.Int64
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + name + "/" + version:
			lookups.Add(1)
			fmt.Fprintf(w, `{"dist":{"tarball":%q,"integrity":%q}}`, srv.URL+"/tgz", sri(tarball))
		case "/tgz":
			w.Write(tarball)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &lookups
}

// A lock entry with only a version installs in both modes, by one path.
func TestNoResolvedEntryInstallsInBothModes(t *testing.T) {
	tarball := makeTarball(t, []tarEntry{
		{name: "package.json", body: `{"name":"mitt","version":"3.0.1","main":"index.js"}`},
		{name: "index.js", body: "module.exports = 'mitt'"},
	})
	srv, lookups := oneVersionRegistry(t, "mitt", "3.0.1", tarball)

	lp := newLocalProject(t)
	lp.writeLock(t, `"web": {"version":"0.0.0"}, "web/node_modules/mitt": {"version":"3.0.1"}`)
	opts := lp.options()
	opts.Registry = srv.URL

	if err := Install(opts); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if _, err := os.Stat(filepath.Join(lp.root, "web", "node_modules", "mitt", "index.js")); err != nil {
		t.Error(err)
	}
	if lookups.Load() != 1 {
		t.Errorf("Install made %d lookups, want 1", lookups.Load())
	}

	idx, err := CachePackages(opts)
	if err != nil {
		t.Fatalf("CachePackages: %v", err)
	}
	if _, _, ok := idx.ResolveImport("mitt", "", ""); !ok {
		t.Error("mitt not resolvable from the index")
	}
}

// Install keeps the integrity the lock has (omit-lockfile-registry-resolved
// writes it without a URL), so a wrong tarball is still refused.
func TestNoResolvedEntryKeepsLockIntegrity(t *testing.T) {
	tarball := makeTarball(t, []tarEntry{{name: "package.json", body: `{"name":"mitt","version":"3.0.1"}`}})
	srv, _ := oneVersionRegistry(t, "mitt", "3.0.1", tarball)

	lp := newLocalProject(t)
	lp.writeLock(t, `"node_modules/mitt": {"version":"3.0.1","integrity":"sha512-AAAA"}`)
	opts := lp.options()
	opts.Registry = srv.URL
	err := Install(opts)
	if err == nil || !strings.Contains(err.Error(), "node_modules/mitt") || !strings.Contains(err.Error(), "integrity") {
		t.Fatalf("err = %v, want an integrity failure naming node_modules/mitt", err)
	}
}

func TestNoResolvedEntryUnknownToRegistryFailsByName(t *testing.T) {
	lp := newLocalProject(t)
	lp.writeLock(t, `"node_modules/ghost": {"version":"1.0.0"}`)
	err := Install(lp.options())
	if err == nil || !strings.Contains(err.Error(), "node_modules/ghost") {
		t.Fatalf("err = %v, want a failure naming node_modules/ghost", err)
	}
}

// A tarball URL that is not the registry's keeps installing when the entry has
// no integrity and the registry does not know the package.
func TestResolvedEntryWithoutIntegrityOffRegistry(t *testing.T) {
	tarball := makeTarball(t, []tarEntry{{name: "package.json", body: `{"name":"own","version":"1.0.0"}`}})
	srv, _ := oneVersionRegistry(t, "other", "1.0.0", tarball)

	lp := newLocalProject(t)
	lp.writeLock(t, fmt.Sprintf(`"node_modules/own": {"version":"1.0.0","resolved":%q}`, srv.URL+"/tgz"))
	opts := lp.options()
	opts.Registry = srv.URL
	if err := Install(opts); err != nil {
		t.Fatalf("Install: %v", err)
	}
}
