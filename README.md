# npmgo — pure Go npm package installer

Reads `package-lock.json`, downloads the pinned tarballs from the npm registry,
verifies their integrity, and extracts them into `node_modules/`. No Node.js,
no npm, no JavaScript runtime — pure Go with zero external dependencies.

## Why

Go projects that embed a web frontend still need npm packages (react, etc.) to
build that frontend. npmgo installs them directly from the lock file, removing
Node.js and npm from the build chain — one static binary does the job.

## Modes

- **Install** (`npmgo install`, `npmgo.Install`): writes `node_modules/` from the
  lock, links `node_modules/.bin`, and runs lifecycle scripts for the project and
  the dependencies it trusts.
- **CacheOnly** (`npmgo.CachePackages`): puts every package in the tarball cache
  and returns an index of them; no `node_modules/`, no scripts.
- **esbuild plugin** (`esbuildplugin.New`): bundles straight from that index.

Every mode installs every kind of lock entry: registry tarballs, `file:` tarballs
and directories, git dependencies and bundled (`inBundle`) packages. See
[CHANGELOG.md](CHANGELOG.md) for what changed in each release.

## Install

```
go install github.com/sopranoworks/npmgo/cmd/npmgo@latest
```

## CLI usage

Run in a directory containing `package-lock.json`:

```
npmgo install                          # install everything into ./node_modules
npmgo install --production             # skip devDependencies
npmgo install --cache-dir /tmp/cache   # use a specific tarball cache
npmgo install --ignore-scripts         # run no lifecycle scripts (see below)
```

Other flags: `--registry URL`, `--token TOKEN` (private registries),
`--concurrency N` (default 8), `--lockfile PATH`, `--target DIR`,
`--timeout DURATION` (default 30s).

Tarballs are cached (content-addressed) under `<user cache>/npmgo` by default,
so repeated installs are near-instant: cached packages are reused and packages
already present at the locked version are skipped.

## Library usage

```go
import "github.com/sopranoworks/npmgo"

err := npmgo.Install(npmgo.Options{
    LockfilePath: "package-lock.json",
    TargetDir:    "node_modules",
})
```

All fields are optional; `Options{}` uses sensible defaults (registry
`https://registry.npmjs.org`, cache `<user cache>/npmgo`, concurrency 8).

## Lifecycle scripts

**A script is arbitrary code from the package**, so a dependency's scripts run
only if the project lists the package in `trustedDependencies` in its
`package.json` (an array of package names, the field Bun reads). There is no
built-in list: with no `trustedDependencies`, no dependency's script runs.

```json
{
  "name": "my-app",
  "trustedDependencies": ["esbuild", "tree-sitter-cli"]
}
```

- The project's own scripts (`preinstall`, `install`, `postinstall`, `prepare` …)
  always run.
- A trusted dependency's `preinstall`, `install` and `postinstall` run in npm's
  order and environment (`node-gyp rebuild` for a `binding.gyp`), and a linked
  directory's `prepare`. They need `node` on `PATH`; an install with nothing to
  run does not.
- **A dependency that has an install script and is not listed fails the install**,
  before anything is unpacked, naming every such package and its script. A project
  whose dependencies have install scripts must list them, or pass
  `--ignore-scripts` (`Options.IgnoreScripts`), which runs no script at all, still
  links `node_modules/.bin`, and logs each script it left unrun.
- Which packages have one is read from the lock: `hasInstallScript` in a v2 or v3
  lock, with the script named from the package's manifest, read from the cached
  tarball without unpacking it. A v1 lock records no such flag, so the manifest of
  every untrusted package is read. A local package is read where it is.
- A package is trusted by its published name, not an alias's. A listed name that
  matches no package in the lock is reported, not an error.
- A package installed without its scripts and trusted later has them run on the
  next install (`node_modules/.npmgo-scripts.json` records the scripts that ran).
- An optional package for another platform, which npm would not install, needs no
  trust: its scripts never run.

## Bundling without node_modules

For Go build pipelines that bundle a frontend, npmgo can populate its tarball
cache without ever extracting a `node_modules` directory, and an esbuild plugin
resolves imports straight from those cached tarballs.

### CacheOnly mode

```go
index, err := npmgo.CachePackages(npmgo.Options{
    LockfilePath: "package-lock.json",
    CacheOnly:    true,
})
// index.Packages maps package names to their cached tarballs.
// No node_modules is created.
```

No script runs in this mode, trusted or not, as there is no `node_modules` for
it to run in. A package with an install script is cached, and fails by name if
it is imported, rather than being bundled incomplete; the message says whether
it is in `trustedDependencies`. Most such packages are tooling that is never
imported. Set `IgnoreScripts: true` to bundle it as it is.

### esbuild plugin

```go
import (
    "github.com/evanw/esbuild/pkg/api"
    "github.com/sopranoworks/npmgo/esbuildplugin"
)

result := api.Build(api.BuildOptions{
    EntryPoints: []string{"src/main.tsx"},
    Bundle:      true,
    Plugins:     []api.Plugin{esbuildplugin.New(index)},
    // ... bundle config
})
// Bundles directly from the tarball cache — no node_modules.
```

The core module (`github.com/sopranoworks/npmgo`) has **zero external
dependencies**. The esbuild plugin (`github.com/sopranoworks/npmgo/esbuildplugin`)
is a separate, nested Go module that depends on esbuild; import it only if you
need it, and the core installer stays dependency-free.

## Features

- Lock file parsing: `lockfileVersion` 1, 2 and 3
- Integrity verification: SHA-512 (also SHA-256 / SHA-1)
- Content-addressed tarball cache, keyed by integrity hash
- Skips packages already installed at the locked version
- Scoped packages (`@scope/name`) and nested `node_modules`
- Local dependencies, in every mode: a `file:` tarball is verified against the
  lock's `integrity` when it has one and installed like a registry tarball; a
  `file:` directory is symlinked, or copied when the lock has no `link` entry
  for it (npm's `install-links`). Paths are relative to the lock file. In
  CacheOnly mode a tarball goes into the cache and a directory is read in place.
- Git dependencies (`git+ssh://`, `git+https://`), in every mode, at the commit
  in the lock, which must be a full hash: a branch or tag fails by name. Public
  GitHub repositories need no `git`; other hosts and private repositories use the
  `git` on `PATH` with your own credentials. A `::path:<dir>` in the URL selects
  a monorepo subdirectory
- Lifecycle scripts, in npm's order and environment, for the project and for the
  dependencies it trusts: see [Lifecycle scripts](#lifecycle-scripts)
- `node_modules/.bin` links
- Bundled dependencies (`inBundle`) come from inside their parent's tarball, in
  every mode, and are never fetched
- An entry that cannot be installed fails the install by name; only an
  `optional` entry is tolerated, and that is logged
- Concurrent downloads
- Private registry support via Bearer token
- Cache-only mode + esbuild plugin: bundle a frontend straight from the
  tarball cache, with no `node_modules` on disk

## Limitations

- Requires a `package-lock.json`; it does not resolve dependencies from
  `package.json` or generate a lock file.
- A `git` dependency with a `prepare` or `prepack` script fails by name: npm would
  build it with the repository's devDependencies, which the lock does not record.
  `--ignore-scripts` installs it unbuilt.
- `bin` is read from `package.json`; `directories.bin` is not.
- Copying a `file:` directory takes every file except `node_modules` and `.git`;
  it does not apply `files` or `.npmignore`, as `npm pack` would.

## License

MIT — see [LICENSE](LICENSE).
