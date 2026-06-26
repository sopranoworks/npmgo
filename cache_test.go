package npmgo

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// logSink collects Logf lines for assertions, safe under concurrency.
type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (l *logSink) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logSink) joined() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// countingRegistry serves is-odd/is-number tarballs and counts tarball GETs.
func countingRegistry(t *testing.T) (*httptest.Server, map[string][]byte, *int32) {
	t.Helper()
	tarballs := map[string][]byte{
		"is-odd":    makeTarball(t, []tarEntry{{name: "package.json", body: `{"name":"is-odd","version":"3.0.1"}`}}),
		"is-number": makeTarball(t, []tarEntry{{name: "package.json", body: `{"name":"is-number","version":"7.0.0"}`}}),
	}
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for key, body := range tarballs {
			if r.URL.Path == "/"+key+".tgz" {
				atomic.AddInt32(&hits, 1)
				w.Write(body)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return srv, tarballs, &hits
}

func twoPackageLock(srvURL string, tb map[string][]byte) string {
	return fmt.Sprintf(`{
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
				"integrity":"%s"
			}
		}
	}`, srvURL, sri(tb["is-odd"]), srvURL, sri(tb["is-number"]))
}

// expectedCachePath mirrors cache.path() for a sha512 integrity string.
func expectedCachePath(t *testing.T, cacheDir, integrity string) string {
	t.Helper()
	_, b64, _ := strings.Cut(integrity, "-")
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("decode integrity: %v", err)
	}
	return filepath.Join(cacheDir, "sha512", hex.EncodeToString(raw)+".tgz")
}

func TestCacheWriteStoresTarballs(t *testing.T) {
	srv, tb, _ := countingRegistry(t)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	lockPath := writeLockfile(t, dir, twoPackageLock(srv.URL, tb))

	if err := Install(Options{
		LockfilePath: lockPath,
		TargetDir:    filepath.Join(dir, "node_modules"),
		Registry:     srv.URL,
		CacheDir:     cacheDir,
	}); err != nil {
		t.Fatalf("install: %v", err)
	}

	for name, body := range tb {
		p := expectedCachePath(t, cacheDir, sri(body))
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("cache file for %s missing: %v", name, err)
		}
		if string(got) != string(body) {
			t.Errorf("cache content for %s differs from served tarball", name)
		}
	}
}

func TestCacheReadAvoidsHTTP(t *testing.T) {
	srv, tb, hits := countingRegistry(t)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	target := filepath.Join(dir, "node_modules")
	lockPath := writeLockfile(t, dir, twoPackageLock(srv.URL, tb))
	opts := Options{LockfilePath: lockPath, TargetDir: target, Registry: srv.URL, CacheDir: cacheDir}

	if err := Install(opts); err != nil {
		t.Fatalf("first install: %v", err)
	}
	if atomic.LoadInt32(hits) != 2 {
		t.Fatalf("first install should download 2, got %d hits", *hits)
	}

	// Remove node_modules but keep the cache; reinstall must hit zero HTTP.
	if err := os.RemoveAll(target); err != nil {
		t.Fatal(err)
	}
	atomic.StoreInt32(hits, 0)

	sink := &logSink{}
	opts.Logf = sink.logf
	if err := Install(opts); err != nil {
		t.Fatalf("second install: %v", err)
	}
	if n := atomic.LoadInt32(hits); n != 0 {
		t.Errorf("cached reinstall made %d HTTP requests, want 0", n)
	}
	if !strings.Contains(sink.joined(), "(2 cached, 0 downloaded") {
		t.Errorf("summary should report all cached:\n%s", sink.joined())
	}
	// Files were re-extracted from cache.
	if _, err := os.Stat(filepath.Join(target, "is-odd/package.json")); err != nil {
		t.Errorf("is-odd not extracted from cache: %v", err)
	}
}

func TestSkipAlreadyInstalled(t *testing.T) {
	srv, tb, hits := countingRegistry(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "node_modules")
	lockPath := writeLockfile(t, dir, twoPackageLock(srv.URL, tb))
	opts := Options{LockfilePath: lockPath, TargetDir: target, Registry: srv.URL, CacheDir: filepath.Join(dir, "cache")}

	if err := Install(opts); err != nil {
		t.Fatalf("first install: %v", err)
	}

	// Mark the extracted files so we can detect any re-extraction.
	marker := filepath.Join(target, "is-odd", "MARKER")
	if err := os.WriteFile(marker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	atomic.StoreInt32(hits, 0)

	sink := &logSink{}
	opts.Logf = sink.logf
	if err := Install(opts); err != nil {
		t.Fatalf("second install: %v", err)
	}

	if n := atomic.LoadInt32(hits); n != 0 {
		t.Errorf("reinstall over existing tree made %d HTTP requests, want 0", n)
	}
	if !strings.Contains(sink.joined(), "2 already installed") {
		t.Errorf("summary should report all already installed:\n%s", sink.joined())
	}
	// Skipped extraction leaves our marker untouched.
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("marker removed => package was re-extracted: %v", err)
	}
}

func TestCacheMissRedownloads(t *testing.T) {
	srv, tb, hits := countingRegistry(t)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	target := filepath.Join(dir, "node_modules")
	lockPath := writeLockfile(t, dir, twoPackageLock(srv.URL, tb))
	opts := Options{LockfilePath: lockPath, TargetDir: target, Registry: srv.URL, CacheDir: cacheDir}

	if err := Install(opts); err != nil {
		t.Fatalf("first install: %v", err)
	}

	// Clear both cache and node_modules: next install must re-download.
	if err := os.RemoveAll(cacheDir); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(target); err != nil {
		t.Fatal(err)
	}
	atomic.StoreInt32(hits, 0)

	if err := Install(opts); err != nil {
		t.Fatalf("second install: %v", err)
	}
	if n := atomic.LoadInt32(hits); n != 2 {
		t.Errorf("after cache clear expected 2 downloads, got %d", n)
	}
}

func TestCorruptCacheRedownloads(t *testing.T) {
	srv, tb, hits := countingRegistry(t)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	target := filepath.Join(dir, "node_modules")
	lockPath := writeLockfile(t, dir, twoPackageLock(srv.URL, tb))
	opts := Options{LockfilePath: lockPath, TargetDir: target, Registry: srv.URL, CacheDir: cacheDir}

	if err := Install(opts); err != nil {
		t.Fatalf("first install: %v", err)
	}

	// Corrupt the cached is-odd tarball and remove node_modules.
	corrupt := expectedCachePath(t, cacheDir, sri(tb["is-odd"]))
	if err := os.WriteFile(corrupt, []byte("garbage not a tarball"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(target); err != nil {
		t.Fatal(err)
	}
	atomic.StoreInt32(hits, 0)

	if err := Install(opts); err != nil {
		t.Fatalf("second install: %v", err)
	}
	// is-odd re-downloaded (corrupt entry rejected); is-number from cache.
	if n := atomic.LoadInt32(hits); n != 1 {
		t.Errorf("expected 1 re-download for the corrupt entry, got %d", n)
	}
	// Cache entry was repaired with valid content.
	got, err := os.ReadFile(corrupt)
	if err != nil || string(got) != string(tb["is-odd"]) {
		t.Errorf("corrupt cache entry not repaired (err=%v)", err)
	}
}
