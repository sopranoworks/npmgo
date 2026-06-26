package npmgo

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestDownloadTarball(t *testing.T) {
	tarball := makeTarball(t, []tarEntry{{name: "package.json", body: "{}"}})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(tarball)
	}))
	defer srv.Close()

	c := newClient(RegistryConfig{URL: srv.URL}, 5*time.Second)
	got, err := c.downloadTarball(srv.URL+"/pkg.tgz", sri(tarball))
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	if len(got) != len(tarball) {
		t.Errorf("got %d bytes, want %d", len(got), len(tarball))
	}
}

func TestDownloadIntegrityMismatchNoRetry(t *testing.T) {
	tarball := makeTarball(t, []tarEntry{{name: "package.json", body: "{}"}})
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Write(tarball)
	}))
	defer srv.Close()

	c := newClient(RegistryConfig{URL: srv.URL}, 5*time.Second)
	// Wrong integrity: must fail immediately, without a retry.
	_, err := c.downloadTarball(srv.URL+"/pkg.tgz", "sha512-"+"AAAA")
	if err == nil {
		t.Fatal("expected integrity failure")
	}
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Errorf("integrity mismatch should not retry: %d server hits", n)
	}
}

func TestDownloadRetriesOnHTTPError(t *testing.T) {
	tarball := makeTarball(t, []tarEntry{{name: "package.json", body: "{}"}})
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Fail the first attempt, succeed on the second.
		if atomic.AddInt32(&hits, 1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Write(tarball)
	}))
	defer srv.Close()

	c := newClient(RegistryConfig{URL: srv.URL}, 5*time.Second)
	if _, err := c.downloadTarball(srv.URL+"/pkg.tgz", sri(tarball)); err != nil {
		t.Fatalf("should recover after retry: %v", err)
	}
	if n := atomic.LoadInt32(&hits); n != 2 {
		t.Errorf("expected 2 attempts, got %d", n)
	}
}

func TestDownloadSendsBearerToken(t *testing.T) {
	tarball := makeTarball(t, []tarEntry{{name: "package.json", body: "{}"}})
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Write(tarball)
	}))
	defer srv.Close()

	c := newClient(RegistryConfig{URL: srv.URL, Token: "secret"}, 5*time.Second)
	if _, err := c.downloadTarball(srv.URL+"/pkg.tgz", sri(tarball)); err != nil {
		t.Fatalf("download: %v", err)
	}
	if gotAuth != "Bearer secret" {
		t.Errorf("Authorization = %q, want %q", gotAuth, "Bearer secret")
	}
}
