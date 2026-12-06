package main

import (
	"fmt"
	"math"
	"sort"
)

// Diff records a single strict-type JSON mismatch between legacy and PlatFarm responses.
type Diff struct {
	Path     string `json:"path"`
	Kind     string `json:"kind"` // status | missing_in_platfarm | extra_in_platfarm | type_mismatch | value_mismatch | length_mismatch
	Legacy   any    `json:"legacy,omitempty"`
	PlatFarm any    `json:"platfarm,omitempty"`
}

// Compare performs a recursive strict-type JSON comparison (e.g. catches string vs number,
// [] vs null, missing/extra keys, and float delta beyond eps).
func Compare(path string, a, b any, ignore map[string]bool, eps float64) []Diff {
	if a == nil && b == nil {
		return nil
	}
	if a == nil || b == nil {
		return []Diff{{Path: path, Kind: "type_mismatch", Legacy: a, PlatFarm: b}}
	}
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok {
			return []Diff{{Path: path, Kind: "type_mismatch", Legacy: typeName(a), PlatFarm: typeName(b)}}
		}
		var out []Diff
		keys := make([]string, 0, len(av)+len(bv))
		seen := make(map[string]bool, len(av)+len(bv))
		for k := range av {
			if !ignore[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
		for k := range bv {
			if !ignore[k] && !seen[k] {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			sub := path + "." + k
			aVal, aOK := av[k]
			bVal, bOK := bv[k]
			if !aOK {
				out = append(out, Diff{Path: sub, Kind: "extra_in_platfarm", PlatFarm: bVal})
				continue
			}
			if !bOK {
				out = append(out, Diff{Path: sub, Kind: "missing_in_platfarm", Legacy: aVal})
				continue
			}
			out = append(out, Compare(sub, aVal, bVal, ignore, eps)...)
		}
		return out

	case []any:
		bv, ok := b.([]any)
		if !ok {
			return []Diff{{Path: path, Kind: "type_mismatch", Legacy: typeName(a), PlatFarm: typeName(b)}}
		}
		var out []Diff
		if len(av) != len(bv) {
			out = append(out, Diff{Path: path, Kind: "length_mismatch", Legacy: len(av), PlatFarm: len(bv)})
		}
		n := len(av)
		if len(bv) < n {
			n = len(bv)
		}
		for i := 0; i < n; i++ {
			out = append(out, Compare(fmt.Sprintf("%s[%d]", path, i), av[i], bv[i], ignore, eps)...)
		}
		return out

	case float64:
		bv, ok := b.(float64)
		if !ok {
			return []Diff{{Path: path, Kind: "type_mismatch", Legacy: a, PlatFarm: b}}
		}
		if math.Abs(av-bv) > eps {
			return []Diff{{Path: path, Kind: "value_mismatch", Legacy: av, PlatFarm: bv}}
		}
		return nil

	case string:
		bv, ok := b.(string)
		if !ok {
			return []Diff{{Path: path, Kind: "type_mismatch", Legacy: a, PlatFarm: b}}
		}
		if av != bv {
			return []Diff{{Path: path, Kind: "value_mismatch", Legacy: av, PlatFarm: bv}}
		}
		return nil

	case bool:
		bv, ok := b.(bool)
		if !ok {
			return []Diff{{Path: path, Kind: "type_mismatch", Legacy: a, PlatFarm: b}}
		}
		if av != bv {
			return []Diff{{Path: path, Kind: "value_mismatch", Legacy: av, PlatFarm: bv}}
		}
		return nil
	}
	return nil
}

func typeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "boolean"
	default:
		return fmt.Sprintf("%T", v)
	}
}
