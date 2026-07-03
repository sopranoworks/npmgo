package esbuildplugin

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evanw/esbuild/pkg/api"
	"github.com/sopranoworks/npmgo"
)

// --- test helpers (this module can't see core's *_test.go helpers) ---

func makeTarball(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		hdr := &tar.Header{Name: "package/" + name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sri(data []byte) string {
	h := sha512.Sum512(data)
	return "sha512-" + base64.StdEncoding.EncodeToString(h[:])
}

// syntheticIndex caches a small react-like package set from a local registry
// and returns the resulting PackageIndex plus the working dir.
func syntheticIndex(t *testing.T) (*npmgo.PackageIndex, string) {
	t.Helper()
	pkgs := map[string]map[string]string{
		"react": {
			"package.json":   `{"name":"react","version":"18.0.0","main":"index.js","exports":{".":{"default":"./index.js"},"./jsx-runtime":"./jsx-runtime.js"}}`,
			"index.js":       `module.exports = { createElement: function(){ return 'REACT_CREATE_ELEMENT_MARKER'; }, Fragment: 'F' };`,
			"jsx-runtime.js": `module.exports = { jsx: function(){ return 'JSX_RUNTIME_MARKER'; } };`,
		},
		"react-dom": {
			"package.json": `{"name":"react-dom","version":"18.0.0","main":"index.js","exports":{".":"./index.js","./client":"./client.js"}}`,
			"index.js":     `var React = require('react'); module.exports = { tag: 'REACT_DOM_INDEX_MARKER', createElement: React.createElement };`,
			"client.js":    `var dom = require('./index.js'); module.exports = { createRoot: function(){ return { render: function(){ return dom.tag + 'CLIENT_MARKER'; } }; } };`,
		},
		"util": {
			"package.json": `{"name":"@scope/util","version":"1.0.0","main":"lib/main.js"}`,
			"lib/main.js":  `module.exports = 'SCOPE_UTIL_MARKER';`,
		},
	}
	tarballs := make(map[string][]byte)
	for k, files := range pkgs {
		tarballs[k] = makeTarball(t, files)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), ".tgz")
		if body, ok := tarballs[key]; ok {
			w.Write(body)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	lock := fmt.Sprintf(`{
		"lockfileVersion": 3,
		"packages": {
			"": {"name":"app"},
			"node_modules/react": {"version":"18.0.0","resolved":"%s/react.tgz","integrity":"%s"},
			"node_modules/react-dom": {"version":"18.0.0","resolved":"%s/react-dom.tgz","integrity":"%s"},
			"node_modules/@scope/util": {"version":"1.0.0","resolved":"%s/util.tgz","integrity":"%s"}
		}
	}`, srv.URL, sri(tarballs["react"]), srv.URL, sri(tarballs["react-dom"]), srv.URL, sri(tarballs["util"]))

	dir := t.TempDir()
	lockPath := filepath.Join(dir, "package-lock.json")
	if err := os.WriteFile(lockPath, []byte(lock), 0o644); err != nil {
		t.Fatal(err)
	}
	idx, err := npmgo.CachePackages(npmgo.Options{
		LockfilePath: lockPath,
		Registry:     srv.URL,
		CacheDir:     filepath.Join(dir, "cache"),
	})
	if err != nil {
		t.Fatalf("CachePackages: %v", err)
	}
	return idx, dir
}

// bundle writes source to an entry file with the given extension and bundles
// it through esbuild with the npmgo plugin.
func bundle(t *testing.T, idx *npmgo.PackageIndex, dir, ext, source string) api.BuildResult {
	t.Helper()
	entry := filepath.Join(dir, "entry"+ext)
	if err := os.WriteFile(entry, []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	return api.Build(api.BuildOptions{
		EntryPoints: []string{entry},
		Bundle:      true,
		Write:       false,
		LogLevel:    api.LogLevelSilent,
		Plugins:     []api.Plugin{New(idx)},
		Define:      map[string]string{"process.env.NODE_ENV": `"production"`},
	})
}

func output(t *testing.T, r api.BuildResult) string {
	t.Helper()
	if len(r.Errors) > 0 {
		t.Fatalf("build errors: %v", r.Errors)
	}
	if len(r.OutputFiles) == 0 {
		t.Fatal("no output files")
	}
	return string(r.OutputFiles[0].Contents)
}

func TestPluginResolvesBareImport(t *testing.T) {
	idx, dir := syntheticIndex(t)
	out := output(t, bundle(t, idx, dir, ".js",
		`import React from 'react'; globalThis.OUT = React.createElement();`))
	if !strings.Contains(out, "REACT_CREATE_ELEMENT_MARKER") {
		t.Errorf("bundle missing react contents:\n%s", out)
	}
}

func TestPluginSubpathImport(t *testing.T) {
	idx, dir := syntheticIndex(t)
	out := output(t, bundle(t, idx, dir, ".js",
		`import { jsx } from 'react/jsx-runtime'; globalThis.OUT = jsx();`))
	if !strings.Contains(out, "JSX_RUNTIME_MARKER") {
		t.Errorf("bundle missing jsx-runtime contents:\n%s", out)
	}
}

func TestPluginScopedImport(t *testing.T) {
	idx, dir := syntheticIndex(t)
	out := output(t, bundle(t, idx, dir, ".js",
		`import u from '@scope/util'; globalThis.OUT = u;`))
	if !strings.Contains(out, "SCOPE_UTIL_MARKER") {
		t.Errorf("bundle missing scoped package contents:\n%s", out)
	}
}

func TestPluginTransitiveResolution(t *testing.T) {
	idx, dir := syntheticIndex(t)
	// react-dom/client -> ./index.js (relative) -> require('react') (bare).
	out := output(t, bundle(t, idx, dir, ".js",
		`import { createRoot } from 'react-dom/client'; globalThis.OUT = createRoot;`))
	for _, marker := range []string{"CLIENT_MARKER", "REACT_DOM_INDEX_MARKER", "REACT_CREATE_ELEMENT_MARKER"} {
		if !strings.Contains(out, marker) {
			t.Errorf("transitive bundle missing %s:\n%s", marker, out)
		}
	}
}

func TestPluginFullBuildTSXNoNodeModules(t *testing.T) {
	idx, dir := syntheticIndex(t)
	src := `
import React from 'react';
import { createRoot } from 'react-dom/client';
const App = () => <div>Hello</div>;
const root = createRoot({} as any);
globalThis.OUT = root.render(App());
`
	out := output(t, bundle(t, idx, dir, ".tsx", src))
	if !strings.Contains(out, "REACT_CREATE_ELEMENT_MARKER") {
		t.Errorf("tsx bundle missing react:\n%s", out)
	}
	// CacheOnly must not have created a node_modules directory.
	if _, err := os.Stat(filepath.Join(dir, "node_modules")); !os.IsNotExist(err) {
		t.Errorf("node_modules should not exist, stat err=%v", err)
	}
}

func TestLoaderFor(t *testing.T) {
	cases := []struct {
		file string
		want api.Loader
	}{
		{"styles.module.css", api.LoaderLocalCSS},
		{"deep/path/theme.module.css", api.LoaderLocalCSS},
		{"styles.css", api.LoaderCSS},
		{"main.js", api.LoaderJS},
		{"main.mjs", api.LoaderJS},
		{"component.jsx", api.LoaderJSX},
		{"types.ts", api.LoaderTS},
		{"component.tsx", api.LoaderTSX},
		{"data.json", api.LoaderJSON},
	}
	for _, tc := range cases {
		if got := loaderFor(tc.file); got != tc.want {
			t.Errorf("loaderFor(%q) = %v, want %v", tc.file, got, tc.want)
		}
	}
}
