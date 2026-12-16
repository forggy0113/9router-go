package guardrails

import (
	"maps"
	"slices"
)

// RewriteStoredStrings transforms decoded JSON string values without changing
// caller-owned data. Only paths to replacements need new maps or slices.
func RewriteStoredStrings(v any, rewrite func(string) (any, bool)) (any, bool) {
	switch t := v.(type) {
	case string:
		return rewrite(t)
	case map[string]any:
		var out map[string]any
		for k, val := range t {
			next, changed := RewriteStoredStrings(val, rewrite)
			if !changed {
				continue
			}
			if out == nil {
				out = maps.Clone(t)
			}
			out[k] = next
		}
		if out != nil {
			return out, true
		}
	case []any:
		var out []any
		for i, val := range t {
			next, changed := RewriteStoredStrings(val, rewrite)
			if !changed {
				continue
			}
			if out == nil {
				out = slices.Clone(t)
			}
			out[i] = next
		}
		if out != nil {
			return out, true
		}
	}
	return v, false
}
