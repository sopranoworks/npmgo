package npmgo

import (
	"fmt"
	"io"
	"net/http"
	"time"
)

const defaultRegistry = "https://registry.npmjs.org"

// RegistryConfig describes how to reach a package registry. Token, when
// set, is sent as a Bearer credential for private-registry access.
type RegistryConfig struct {
	URL   string // base registry URL (used for relative-path fallbacks)
	Token string // optional Bearer token for private registries
}

// client downloads and verifies tarballs.
type client struct {
	http *http.Client
	cfg  RegistryConfig
}

func newClient(cfg RegistryConfig, timeout time.Duration) *client {
	if cfg.URL == "" {
		cfg.URL = defaultRegistry
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &client{
		http: &http.Client{Timeout: timeout},
		cfg:  cfg,
	}
}

// downloadTarball fetches url, verifies it against integrity, and returns
// the tarball bytes. Transient HTTP failures are retried once. An
// integrity mismatch fails immediately and is never retried, since a
// mismatching body indicates tampering rather than a transient error.
func (c *client) downloadTarball(url, integrity string) ([]byte, error) {
	const attempts = 2
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		data, err := c.fetch(url)
		if err != nil {
			lastErr = err
			continue
		}
		if err := verifyIntegrity(data, integrity); err != nil {
			return nil, fmt.Errorf("%s: %w", url, err)
		}
		return data, nil
	}
	return nil, fmt.Errorf("download %s failed after %d attempts: %w", url, attempts, lastErr)
}

// fetch performs a single GET. The default http.Client follows redirects.
func (c *client) fetch(url string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if c.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		// Drain a little of the body for context, then discard.
		io.CopyN(io.Discard, resp.Body, 512)
		return nil, fmt.Errorf("unexpected status %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	return data, nil
}
