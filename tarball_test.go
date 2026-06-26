package npmgo

import (
	"os"
	"path/filepath"
	"testing"
)

// writeTarball builds a tarball from name->content and writes it to a temp
// file, returning the path.
func writeTarball(t *testing.T, files map[string]string) string {
	t.Helper()
	entries := make([]tarEntry, 0, len(files))
	for name, body := range files {
		entries = append(entries, tarEntry{name: name, body: body})
	}
	data := makeTarball(t, entries)
	p := filepath.Join(t.TempDir(), "pkg.tgz")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTarballReadFileAndList(t *testing.T) {
	p := writeTarball(t, map[string]string{
		"package.json": `{"name":"x","version":"1.0.0"}`,
		"index.js":     "module.exports = 1",
		"lib/util.js":  "// util",
	})
	r, err := OpenTarball(p)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	got, err := r.ReadFile("index.js")
	if err != nil || string(got) != "module.exports = 1" {
		t.Errorf("ReadFile index.js = %q, %v", got, err)
	}
	// Leading ./ is normalized.
	if got, err := r.ReadFile("./lib/util.js"); err != nil || string(got) != "// util" {
		t.Errorf("ReadFile ./lib/util.js = %q, %v", got, err)
	}
	if _, err := r.ReadFile("missing.js"); err == nil {
		t.Error("expected error for missing file")
	}

	list := r.List()
	if len(list) != 3 {
		t.Errorf("List len = %d, want 3: %v", len(list), list)
	}
	// Sorted.
	for i := 1; i < len(list); i++ {
		if list[i-1] > list[i] {
			t.Errorf("List not sorted: %v", list)
		}
	}
}

func TestTarballReadPackageJSON(t *testing.T) {
	p := writeTarball(t, map[string]string{
		"package.json": `{"name":"react","version":"18.3.1","main":"index.js","module":"esm/index.js"}`,
		"index.js":     "",
	})
	r, err := OpenTarball(p)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	pj, err := r.ReadPackageJSON()
	if err != nil {
		t.Fatalf("ReadPackageJSON: %v", err)
	}
	if pj.Name != "react" || pj.Version != "18.3.1" || pj.Main != "index.js" || pj.Module != "esm/index.js" {
		t.Errorf("parsed package.json = %+v", pj)
	}
}
