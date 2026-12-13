package template

// Merge returns base with overlay merged into it, the way a JSON merge patch (RFC 7386) does:
// maps are merged key by key, a key whose overlay value is null is removed, and anything else (a
// list, a scalar) replaces what base holds as a whole. Neither argument is changed.
//
// It is how an AllowListPatch in Update mode writes its rendered patch and its revert, and the
// merge() function of the expressions, so that a template can change one key of a map it read from
// .self without spelling out the others.
func Merge(base, overlay map[string]any) map[string]any {
	out := make(map[string]any, len(base))
	for k, v := range base {
		out[k] = copyValue(v)
	}
	for k, ov := range overlay {
		switch o := ov.(type) {
		case nil:
			delete(out, k)
		case map[string]any:
			b, _ := out[k].(map[string]any)
			out[k] = Merge(b, o)
		default:
			out[k] = copyValue(ov)
		}
	}
	return out
}

// copyValue copies the maps and lists of a decoded JSON value.
func copyValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = copyValue(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = copyValue(e)
		}
		return out
	}
	return v
}
