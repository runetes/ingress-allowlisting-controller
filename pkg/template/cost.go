package template

import "github.com/google/cel-go/common/types/ref"

// runtimeCosts charges the helpers that copy what they are given for what they copy: cel-go charges
// a function of the engine one unit whatever its arguments, so merge(.self, ...) would cost the
// same on a target of ten fields and of ten thousand, and the cost limit would not bound a patch or
// a revert that merges what .self holds.
type runtimeCosts struct{}

// CallCost is the cost of one call: one unit, plus one per value (map entry, list element, scalar)
// of the arguments of merge. nil leaves the default cost of cel-go.
func (runtimeCosts) CallCost(function, _ string, args []ref.Val, _ ref.Val) *uint64 {
	if function != "merge" {
		return nil
	}
	cost := uint64(1)
	for _, a := range args {
		native, err := toNative(a)
		if err != nil {
			continue
		}
		cost += countValues(native)
	}
	return &cost
}

func countValues(v any) uint64 {
	switch x := v.(type) {
	case map[string]any:
		n := uint64(1)
		for _, e := range x {
			n += countValues(e)
		}
		return n
	case []any:
		n := uint64(1)
		for _, e := range x {
			n += countValues(e)
		}
		return n
	}
	return 1
}
