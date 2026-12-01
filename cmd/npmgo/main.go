// Command npmgo is a minimal, pure-Go npm package installer driven by
// package-lock.json.
//
// Usage:
//
//	npmgo install [--production] [--cache-dir DIR] [--registry URL]
//	              [--token TOKEN] [--concurrency N] [--lockfile PATH]
//	              [--target DIR] [--ignore-scripts]
package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/sopranoworks/npmgo"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	switch os.Args[1] {
	case "install", "i":
		os.Exit(runInstall(os.Args[2:]))
	case "-h", "--help", "help":
		usage()
		os.Exit(0)
	default:
		fmt.Fprintf(os.Stderr, "npmgo: unknown command %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

func runInstall(args []string) int {
	fs := flag.NewFlagSet("install", flag.ExitOnError)
	var (
		production  = fs.Bool("production", false, "skip devDependencies")
		cacheDir    = fs.String("cache-dir", "", "tarball cache directory (default <user cache>/npmgo)")
		registry    = fs.String("registry", "", "registry base URL (default https://registry.npmjs.org)")
		token       = fs.String("token", "", "Bearer token for a private registry")
		concurrency = fs.Int("concurrency", 8, "number of concurrent downloads")
		lockfile    = fs.String("lockfile", "package-lock.json", "path to package-lock.json")
		target      = fs.String("target", "node_modules", "install directory")
		timeout     = fs.Duration("timeout", 30*time.Second, "per-download timeout")
		noScripts   = fs.Bool("ignore-scripts", false, "run no lifecycle scripts, and install dependencies whose scripts are not in package.json trustedDependencies")
	)
	fs.Parse(args)

	opts := npmgo.Options{
		LockfilePath: *lockfile,
		TargetDir:    *target,
		CacheDir:     *cacheDir,
		Registry:     *registry,
		Token:        *token,
		Concurrency:  *concurrency,
		Production:   *production,
		Timeout:      *timeout,

		IgnoreScripts: *noScripts,

		Logf: func(format string, args ...any) {
			fmt.Printf(format+"\n", args...)
		},
	}

	if err := npmgo.Install(opts); err != nil {
		fmt.Fprintf(os.Stderr, "npmgo: %v\n", err)
		return 1
	}
	return 0
}

func usage() {
	fmt.Fprint(os.Stderr, `npmgo — pure-Go npm package installer

Usage:
  npmgo install [flags]

Flags:
  --production         skip devDependencies
  --cache-dir DIR      tarball cache directory (default <user cache>/npmgo)
  --registry URL       registry base URL (default https://registry.npmjs.org)
  --token TOKEN        Bearer token for a private registry
  --concurrency N      number of concurrent downloads (default 8)
  --lockfile PATH      path to package-lock.json (default package-lock.json)
  --target DIR         install directory (default node_modules)
  --timeout DURATION   per-download timeout (default 30s)
  --ignore-scripts     do not run lifecycle scripts
`)
}
