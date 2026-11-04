package npmgo

import (
	"testing"
)

func TestParseLockfileV3(t *testing.T) {
	pkgs, err := ParseLockfileFile("testdata/package-lock.json")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	byPath := make(map[string]Package)
	for _, p := range pkgs {
		byPath[p.Path] = p
	}

	// Root ("") is left out; the local-pkg link is a dependency like the rest.
	if lp := byPath["node_modules/local-pkg"]; !lp.Link || lp.Resolved != "file:../local-pkg" {
		t.Errorf("local-pkg = %+v, want a link to file:../local-pkg", lp)
	}
	if len(pkgs) != 5 {
		t.Fatalf("expected 5 packages, got %d: %v", len(pkgs), keys(byPath))
	}

	isOdd, ok := byPath["node_modules/is-odd"]
	if !ok {
		t.Fatal("missing node_modules/is-odd")
	}
	if isOdd.Version != "3.0.1" {
		t.Errorf("is-odd version = %q, want 3.0.1", isOdd.Version)
	}
	if isOdd.Resolved != "https://registry.npmjs.org/is-odd/-/is-odd-3.0.1.tgz" {
		t.Errorf("is-odd resolved = %q", isOdd.Resolved)
	}
	if isOdd.Dev {
		t.Error("is-odd should not be dev")
	}

	if dev := byPath["node_modules/is-number"]; !dev.Dev {
		t.Error("is-number should be marked dev")
	}

	// Nested node_modules path is preserved verbatim.
	if _, ok := byPath["node_modules/is-odd/node_modules/is-number"]; !ok {
		t.Error("nested is-number path not parsed")
	}

	// Optional scoped package retains its flag.
	if scoped := byPath["node_modules/@scoped/example"]; !scoped.Optional {
		t.Error("@scoped/example should be optional")
	}

	// Output is sorted by path for determinism.
	for i := 1; i < len(pkgs); i++ {
		if pkgs[i-1].Path > pkgs[i].Path {
			t.Errorf("packages not sorted: %q before %q", pkgs[i-1].Path, pkgs[i].Path)
		}
	}
}

func TestParseLockfileLegacyV1(t *testing.T) {
	data := []byte(`{
		"lockfileVersion": 1,
		"dependencies": {
			"is-odd": {
				"version": "3.0.1",
				"resolved": "https://registry.npmjs.org/is-odd/-/is-odd-3.0.1.tgz",
				"integrity": "sha512-x",
				"requires": {"is-number": "^6.0.0"},
				"dependencies": {
					"is-number": {
						"version": "6.0.0",
						"resolved": "https://registry.npmjs.org/is-number/-/is-number-6.0.0.tgz",
						"integrity": "sha512-y"
					}
				}
			}
		}
	}`)
	pkgs, err := ParseLockfile(data)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(pkgs) != 2 {
		t.Fatalf("expected 2 packages, got %d", len(pkgs))
	}

	byPath := make(map[string]Package)
	for _, p := range pkgs {
		byPath[p.Path] = p
	}
	if _, ok := byPath["node_modules/is-odd"]; !ok {
		t.Error("missing node_modules/is-odd")
	}
	if _, ok := byPath["node_modules/is-odd/node_modules/is-number"]; !ok {
		t.Error("missing nested is-number")
	}
}

func TestParseLockfileEmpty(t *testing.T) {
	if _, err := ParseLockfile([]byte(`{"lockfileVersion":3}`)); err == nil {
		t.Error("expected error for lockfile with no packages")
	}
	if _, err := ParseLockfile([]byte(`not json`)); err == nil {
		t.Error("expected error for invalid JSON")
	}
}

func keys(m map[string]Package) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
