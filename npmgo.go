// Package npmgo installs npm dependencies from a package-lock.json into a
// node_modules directory. It is pure Go with no external dependencies:
// parse the lock file, download tarballs from the registry, verify their
// SHA-512 integrity, and extract them to disk.
package npmgo

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Options configures an Install.
type Options struct {
	LockfilePath string // default: "package-lock.json"
	TargetDir    string // default: "node_modules"
	CacheDir     string // default: "" (no cache in phase 1)
	Registry     string // default: "https://registry.npmjs.org"
	Token        string // optional Bearer token for private registries
	Concurrency  int    // default: 8
	Production   bool   // skip devDependencies when true
	Timeout      time.Duration

	// Logf, when set, receives human-readable progress lines. It may be
	// called concurrently and must be safe for concurrent use.
	Logf func(format string, args ...any)
}

func (o *Options) applyDefaults() {
	if o.LockfilePath == "" {
		o.LockfilePath = "package-lock.json"
	}
	if o.TargetDir == "" {
		o.TargetDir = "node_modules"
	}
	if o.Registry == "" {
		o.Registry = defaultRegistry
	}
	if o.Concurrency <= 0 {
		o.Concurrency = 8
	}
}

func (o *Options) logf(format string, args ...any) {
	if o.Logf != nil {
		o.Logf(format, args...)
	}
}

// Install reads the lock file referenced by opts, then downloads, verifies
// and extracts every (non-skipped) package into opts.TargetDir.
//
// Optional-dependency download failures are logged and tolerated; any other
// package failure aborts the install and is returned.
func Install(opts Options) error {
	opts.applyDefaults()

	pkgs, err := ParseLockfileFile(opts.LockfilePath)
	if err != nil {
		return err
	}

	work := make([]Package, 0, len(pkgs))
	for _, p := range pkgs {
		if opts.Production && p.Dev {
			continue
		}
		work = append(work, p)
	}
	opts.logf("resolved %d package(s) (%d skipped)", len(work), len(pkgs)-len(work))

	c := newClient(RegistryConfig{URL: opts.Registry, Token: opts.Token}, opts.Timeout)

	var (
		sem      = make(chan struct{}, opts.Concurrency)
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
		done     atomic.Int64
		bytes    atomic.Int64
	)
	total := len(work)

	for _, p := range work {
		mu.Lock()
		aborted := firstErr != nil
		mu.Unlock()
		if aborted {
			break
		}

		wg.Add(1)
		sem <- struct{}{}
		go func(p Package) {
			defer wg.Done()
			defer func() { <-sem }()

			n, err := installOne(c, p, opts)
			if err != nil {
				if p.Optional {
					opts.logf("skip optional %s: %v", p.Path, err)
					return
				}
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("%s: %w", p.Path, err)
				}
				mu.Unlock()
				return
			}
			bytes.Add(int64(n))
			opts.logf("[%d/%d] %s@%s (%d bytes)", done.Add(1), total, packageName(p.Path), p.Version, n)
		}(p)
	}
	wg.Wait()

	if firstErr != nil {
		return firstErr
	}
	opts.logf("installed %d package(s), %d bytes downloaded", total, bytes.Load())
	return nil
}

// installOne downloads and extracts a single package, returning the number
// of tarball bytes downloaded.
func installOne(c *client, p Package, opts Options) (int, error) {
	data, err := c.downloadTarball(p.Resolved, p.Integrity)
	if err != nil {
		return 0, err
	}
	target := installTarget(opts.TargetDir, p.Path)
	if err := extractPackage(data, target); err != nil {
		return len(data), fmt.Errorf("extract: %w", err)
	}
	return len(data), nil
}

// installTarget maps a lockfile path ("node_modules/react" or a nested
// "node_modules/a/node_modules/b") onto opts.TargetDir by replacing the
// leading "node_modules/" segment with TargetDir.
func installTarget(targetDir, lockPath string) string {
	rel := strings.TrimPrefix(lockPath, "node_modules/")
	return filepath.Join(targetDir, filepath.FromSlash(rel))
}

// packageName extracts the package name from a lockfile install path,
// e.g. "node_modules/a/node_modules/@scope/b" -> "@scope/b".
func packageName(lockPath string) string {
	idx := strings.LastIndex(lockPath, "node_modules/")
	if idx < 0 {
		return lockPath
	}
	return lockPath[idx+len("node_modules/"):]
}
