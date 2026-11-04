package esbuildplugin_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evanw/esbuild/pkg/api"
	"github.com/sopranoworks/npmgo"
	"github.com/sopranoworks/npmgo/esbuildplugin"
)

// tgz builds an npm tarball from package-relative files.
func tgz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		hdr := &tar.Header{Name: "package/" + name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))}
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

// TestLocalDependenciesBundle is Shoka's case in miniature: bundling from a
// clean checkout, with no node_modules and an empty cache, where the imports
// come from a file: tarball (with a subpath export and a CSS file) and a file:
// directory. The registry is unreachable, so neither can come from there.
func TestLocalDependenciesBundle(t *testing.T) {
	dir := t.TempDir()
	write := func(rel string, data []byte) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("vendor/core-1.2.0.tgz", tgz(t, map[string]string{
		"package.json": `{"name":"@acme/core","version":"1.2.0","exports":{".":"./index.js","./screens":"./screens.js","./tokens.css":"./tokens.css"}}`,
		"index.js":     `export const core = "FROM_TARBALL";`,
		"screens.js":   `export const screens = "FROM_SUBPATH";`,
		"tokens.css":   `.from-tarball-css { color: red; }`,
	}))
	write("libs/dirdep/package.json", []byte(`{"name":"dirdep","version":"2.0.0","main":"src/index.ts"}`))
	write("libs/dirdep/src/index.ts", []byte(`import { helper } from "./helper"; export const dirdep: string = helper;`))
	write("libs/dirdep/src/helper.ts", []byte(`export const helper: string = "FROM_DIRECTORY";`))
	write("package-lock.json", []byte(`{"lockfileVersion":3,"packages":{
		"":{"name":"app"},
		"node_modules/@acme/core":{"version":"1.2.0","resolved":"file:vendor/core-1.2.0.tgz"},
		"node_modules/dirdep":{"resolved":"libs/dirdep","link":true},
		"libs/dirdep":{"version":"2.0.0"}}}`))
	write("main.ts", []byte(`
import { core } from "@acme/core";
import { screens } from "@acme/core/screens";
import "@acme/core/tokens.css";
import { dirdep } from "dirdep";
console.log(core, screens, dirdep);
`))

	idx, err := npmgo.CachePackages(npmgo.Options{
		LockfilePath: filepath.Join(dir, "package-lock.json"),
		CacheDir:     filepath.Join(dir, "cache"),
		Registry:     "http://127.0.0.1:1",
	})
	if err != nil {
		t.Fatalf("CachePackages: %v", err)
	}

	result := api.Build(api.BuildOptions{
		EntryPoints: []string{filepath.Join(dir, "main.ts")},
		Bundle:      true,
		Outdir:      filepath.Join(dir, "out"),
		Format:      api.FormatESModule,
		Plugins:     []api.Plugin{esbuildplugin.New(idx)},
	})
	if len(result.Errors) > 0 {
		t.Fatalf("esbuild: %+v", result.Errors)
	}

	var out strings.Builder
	for _, f := range result.OutputFiles {
		out.Write(f.Contents)
	}
	for _, want := range []string{"FROM_TARBALL", "FROM_SUBPATH", "from-tarball-css", "FROM_DIRECTORY"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("bundle is missing %s", want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "node_modules")); err == nil {
		t.Error("node_modules was created")
	}
}
