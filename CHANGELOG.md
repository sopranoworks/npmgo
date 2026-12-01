# Changelog

`github.com/sopranoworks/npmgo` and `github.com/sopranoworks/npmgo/esbuildplugin`
are released together, under the tags `vX.Y.Z` and `esbuildplugin/vX.Y.Z`.

## 0.5.0

### Behaviour changes

- **Lifecycle scripts (new).** `npmgo install` runs lifecycle scripts, where
  0.4.1 ran none: the project's own, always, and a dependency's only if the
  project's `package.json` lists it in `trustedDependencies`. **A dependency that
  has an install script and is not listed fails the install**, before anything
  is unpacked, naming each such package and its script. A project whose
  dependencies have install scripts must list them, or install with
  `--ignore-scripts` / `Options.IgnoreScripts`, which runs no script and logs what
  it left unrun. Scripts need `node` on `PATH`. See the README's "Lifecycle
  scripts".
- **CacheOnly fails on an imported package with an install script.**
  `PackageIndex.Reader` and the new `PackageIndex.ImportError` return an error,
  naming the package and the script and saying whether it is in
  `trustedDependencies`, since the script cannot run there and the package may be
  incomplete. The esbuild plugin stops the build with it. Packages with scripts
  that are not imported are cached as before. `IgnoreScripts: true` serves them as
  they are.
- **`ParseLockfile` returns local entries.** Entries with a `file:` or `link:`
  source, which 0.4.1 dropped, are returned (`Package.Link` marks a symlinked
  directory), and every mode installs them. A caller that iterates the result
  sees entries whose `Resolved` is a path, not a URL.
- **Lock paths outside `node_modules/` install under the project root.** A
  dependency of a linked directory or workspace (`web/node_modules/react`) is
  placed at `<lock dir>/web/node_modules/react`, where Node looks for it, not
  under `TargetDir` (0.4.1 put it at `node_modules/web/node_modules/react`).
- Git dependencies require the lock's fragment to be a full commit hash; a lock
  naming a branch or tag (`#main`) fails by name instead of following it.

### Fixed

- `file:` dependencies (tarballs and directories) were skipped in every mode; a
  project depending on a vendored tarball installed without it. A tarball is
  verified against the lock's `integrity`; a directory is symlinked for a `link`
  entry and copied without one, as npm does; CacheOnly reads it in place.
- Lock entries with a version and no `resolved` URL failed `npmgo install`; they
  are looked up on the registry, as CacheOnly already did.
- `inBundle` (v1 `bundled`) entries failed `npmgo install`, and CacheOnly fetched
  them from the registry, serving the registry's package of the same name in place
  of the bundled one. They now come only from inside the parent's tarball.
- Git dependencies were only supported by CacheOnly, only on github.com, and
  followed a moving ref. They now install in every mode at the locked commit; hosts
  other than public GitHub use the `git` on `PATH` without prompting;
  `::path:<dir>` selects a subdirectory; the cache is keyed by commit.
- Packages whose install script produces files (a downloaded binary) installed
  incomplete: see the scripts change above.
- `node_modules/.bin` links are made, in every install, `--ignore-scripts`
  included.
- A `package.json` with a non-string `main` or `module` (`"main": false`) no longer
  stops an install or makes the package unresolvable.

### Added

- `Options.IgnoreScripts` and `npmgo install --ignore-scripts`.
- `package.json` `trustedDependencies`.
- `Package` fields `Link`, `InBundle`, `BundledIn`, `Peer`, `DevOptional`, `OS`,
  `CPU`, `HasInstallScript`.
- `CachedPackage.Dir` (a local directory dependency) and `CachedPackage.Subdir` (a
  bundled package inside its parent).
- `PackageIndex.ImportError`.
- `PackageJSON` fields `Scripts`, `Bin`, `Gypfile`.

### esbuildplugin

- Requires `github.com/sopranoworks/npmgo v0.5.0` (0.4.1 required v0.1.0, and so
  relied on the consumer requiring a newer one).
- A bare import of a package that `PackageIndex.ImportError` refuses stops the
  build with that error.
