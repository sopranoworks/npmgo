package npmgo

import (
	"encoding/json"
	"strings"
)

// PackageJSON holds the subset of package.json fields needed for module
// resolution. Exports and Browser are kept raw because their shapes vary
// (string, condition map, or subpath map) and are parsed on demand.
type PackageJSON struct {
	Name    string          `json:"name"`
	Version string          `json:"version"`
	Main    string          `json:"main"`
	Module  string          `json:"module"`
	Exports json.RawMessage `json:"exports"`
	Imports json.RawMessage `json:"imports"`
	Browser json.RawMessage `json:"browser"`

	Scripts scriptSet       `json:"scripts"`
	Bin     json.RawMessage `json:"bin"`
	Gypfile json.RawMessage `json:"gypfile"` // false turns off the binding.gyp default
}

// UnmarshalJSON reads a manifest as it comes. Published packages hold all sorts of
// things in these fields, such as dunder-proto's "main": false; a field that is
// not a string counts as absent, and does not make the package unreadable.
func (pj *PackageJSON) UnmarshalJSON(data []byte) error {
	type plain PackageJSON
	aux := struct {
		*plain
		Name    any `json:"name"`
		Version any `json:"version"`
		Main    any `json:"main"`
		Module  any `json:"module"`
	}{plain: (*plain)(pj)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	pj.Name, _ = aux.Name.(string)
	pj.Version, _ = aux.Version.(string)
	pj.Main, _ = aux.Main.(string)
	pj.Module, _ = aux.Module.(string)
	return nil
}

// scriptSet is the string-valued part of "scripts". Published manifests hold all
// sorts of things; one odd value must not make the package unreadable.
type scriptSet map[string]string

func (s *scriptSet) UnmarshalJSON(data []byte) error {
	var all map[string]any
	if json.Unmarshal(data, &all) != nil {
		return nil
	}
	*s = make(scriptSet, len(all))
	for name, v := range all {
		if script, ok := v.(string); ok {
			(*s)[name] = script
		}
	}
	return nil
}

// binEntries returns the package's executables by name. A plain string names
// one, called after the package without its scope.
func (pj *PackageJSON) binEntries() map[string]string {
	if len(pj.Bin) == 0 {
		return nil
	}
	var one string
	if json.Unmarshal(pj.Bin, &one) == nil {
		name := pj.Name[strings.LastIndex(pj.Name, "/")+1:]
		if one == "" || name == "" {
			return nil
		}
		return map[string]string{name: one}
	}
	var many map[string]string
	if json.Unmarshal(pj.Bin, &many) != nil {
		return nil
	}
	return many
}

// conditionPriority is the order in which export/condition keys are tried.
// It is biased toward browser ESM bundling: prefer browser and ESM entries,
// fall back to default/require (CommonJS).
var conditionPriority = []string{"browser", "import", "module", "default", "require", "node"}

// mainEntry returns the package's main entry file, applying the Node.js
// resolution order: exports["."] -> module -> main -> index.js.
func (pj *PackageJSON) mainEntry() string {
	if entry, ok := resolveExports(pj.Exports, "."); ok {
		return entry
	}
	if pj.Module != "" {
		return pj.Module
	}
	if pj.Main != "" {
		return pj.Main
	}
	return "index.js"
}

// subpathEntry resolves a subpath import (e.g. "jsx-runtime" for
// "react/jsx-runtime"). It consults the exports map first, then falls back
// to treating the subpath as a direct file path.
func (pj *PackageJSON) subpathEntry(subpath string) string {
	if entry, ok := resolveExports(pj.Exports, "./"+subpath); ok {
		return entry
	}
	return subpath
}

// importsEntry resolves a Node.js internal import specifier (one beginning
// with "#", looked up in the package's "imports" map) to a target file. The
// map values may be plain strings or condition maps, resolved with the same
// browser-biased condition priority as exports.
func (pj *PackageJSON) importsEntry(spec string) (string, bool) {
	if len(pj.Imports) == 0 {
		return "", false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(pj.Imports, &m) != nil {
		return "", false
	}
	v, ok := m[spec]
	if !ok {
		return "", false
	}
	return resolveConditions(v)
}

// resolveExports resolves a subpath ("." or "./name") against a raw exports
// value. It understands three shapes:
//   - string:            "./index.js"            (only valid for ".")
//   - condition map:     {"import": "./esm.js", "default": "./cjs.js"}
//   - subpath map:       {".": ..., "./client": ...}
//
// and condition maps nested within subpath entries.
func resolveExports(raw json.RawMessage, subpath string) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}

	// Try as a string first (sugar for the "." entry).
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if subpath == "." {
			return s, true
		}
		return "", false
	}

	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return "", false
	}

	if isSubpathMap(m) {
		if v, ok := m[subpath]; ok {
			return resolveConditions(v)
		}
		return "", false
	}

	// A bare condition map applies only to the "." subpath.
	if subpath == "." {
		return resolveConditions(raw)
	}
	return "", false
}

// resolveConditions resolves a value that is either a target string or a map
// of conditions to targets, picking the first condition in conditionPriority.
func resolveConditions(raw json.RawMessage) (string, bool) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, true
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return "", false
	}
	for _, cond := range conditionPriority {
		if v, ok := m[cond]; ok {
			if r, ok := resolveConditions(v); ok {
				return r, true
			}
		}
	}
	return "", false
}

// isSubpathMap reports whether a map's keys are subpaths ("." / "./x") rather
// than condition names ("import", "default", ...).
func isSubpathMap(m map[string]json.RawMessage) bool {
	for k := range m {
		if k == "." || strings.HasPrefix(k, "./") {
			return true
		}
	}
	return false
}

// splitSpecifier splits a bare import specifier into its package name and
// subpath, handling scoped packages:
//
//	"react"                 -> ("react", "")
//	"react/jsx-runtime"     -> ("react", "jsx-runtime")
//	"@tanstack/react-query" -> ("@tanstack/react-query", "")
//	"@scope/pkg/sub/path"   -> ("@scope/pkg", "sub/path")
func splitSpecifier(spec string) (name, subpath string) {
	parts := strings.Split(spec, "/")
	if strings.HasPrefix(spec, "@") {
		if len(parts) < 2 {
			return spec, ""
		}
		name = parts[0] + "/" + parts[1]
		subpath = strings.Join(parts[2:], "/")
		return name, subpath
	}
	name = parts[0]
	subpath = strings.Join(parts[1:], "/")
	return name, subpath
}
