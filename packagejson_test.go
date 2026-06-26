package npmgo

import (
	"encoding/json"
	"testing"
)

func TestResolveExportsString(t *testing.T) {
	raw := json.RawMessage(`"./index.js"`)
	if got, ok := resolveExports(raw, "."); !ok || got != "./index.js" {
		t.Errorf("string exports . = %q, %v", got, ok)
	}
	if _, ok := resolveExports(raw, "./client"); ok {
		t.Error("string exports should not resolve a subpath")
	}
}

func TestResolveExportsConditionMap(t *testing.T) {
	// Bare condition map applies to "." only; import preferred over require.
	raw := json.RawMessage(`{"require":"./cjs.js","import":"./esm.js","default":"./d.js"}`)
	if got, ok := resolveExports(raw, "."); !ok || got != "./esm.js" {
		t.Errorf("condition map . = %q, %v (want ./esm.js)", got, ok)
	}
	if _, ok := resolveExports(raw, "./client"); ok {
		t.Error("condition map should not resolve a subpath")
	}
}

func TestResolveExportsSubpathMap(t *testing.T) {
	raw := json.RawMessage(`{
		".": {"default":"./index.js"},
		"./jsx-runtime": "./jsx-runtime.js",
		"./client": {"import":"./client.mjs","default":"./client.js"}
	}`)
	cases := map[string]string{
		".":             "./index.js",
		"./jsx-runtime": "./jsx-runtime.js",
		"./client":      "./client.mjs",
	}
	for sub, want := range cases {
		if got, ok := resolveExports(raw, sub); !ok || got != want {
			t.Errorf("exports[%q] = %q, %v (want %q)", sub, got, ok, want)
		}
	}
	if _, ok := resolveExports(raw, "./missing"); ok {
		t.Error("unknown subpath should not resolve")
	}
}

func TestMainEntryFallbackOrder(t *testing.T) {
	// exports wins over module/main.
	pj := &PackageJSON{Exports: json.RawMessage(`"./from-exports.js"`), Module: "from-module.js", Main: "from-main.js"}
	if got := pj.mainEntry(); got != "./from-exports.js" {
		t.Errorf("exports should win: %q", got)
	}
	// module wins over main.
	pj = &PackageJSON{Module: "from-module.js", Main: "from-main.js"}
	if got := pj.mainEntry(); got != "from-module.js" {
		t.Errorf("module should win over main: %q", got)
	}
	// main next.
	pj = &PackageJSON{Main: "from-main.js"}
	if got := pj.mainEntry(); got != "from-main.js" {
		t.Errorf("main expected: %q", got)
	}
	// index.js last.
	pj = &PackageJSON{}
	if got := pj.mainEntry(); got != "index.js" {
		t.Errorf("index.js fallback expected: %q", got)
	}
}

func TestSplitSpecifier(t *testing.T) {
	cases := []struct {
		spec, name, sub string
	}{
		{"react", "react", ""},
		{"react/jsx-runtime", "react", "jsx-runtime"},
		{"@tanstack/react-query", "@tanstack/react-query", ""},
		{"@scope/pkg/sub/deep", "@scope/pkg", "sub/deep"},
	}
	for _, c := range cases {
		name, sub := splitSpecifier(c.spec)
		if name != c.name || sub != c.sub {
			t.Errorf("splitSpecifier(%q) = (%q,%q), want (%q,%q)", c.spec, name, sub, c.name, c.sub)
		}
	}
}
