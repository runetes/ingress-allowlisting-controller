package template_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

// Merge is the write of an AllowListPatch in Update mode: maps merge by key, a null removes the key,
// lists and scalars are replaced as a whole.
func TestMerge(t *testing.T) {
	base := map[string]any{
		"keep":   "x",
		"drop":   "y",
		"nested": map[string]any{"a": int64(1), "b": int64(2)},
		"list":   []any{"one", "two"},
	}
	overlay := map[string]any{
		"drop":   nil,
		"nested": map[string]any{"b": int64(3), "c": map[string]any{"d": "e"}},
		"list":   []any{"three"},
		"new":    true,
	}

	got := template.Merge(base, overlay)

	assert.Equal(t, map[string]any{
		"keep":   "x",
		"nested": map[string]any{"a": int64(1), "b": int64(3), "c": map[string]any{"d": "e"}},
		"list":   []any{"three"},
		"new":    true,
	}, got)
	assert.Contains(t, base, "drop", "the base is not changed")
	assert.Equal(t, []any{"one", "two"}, base["list"])
}

func TestMergeOfANullOverANonMapKeyOnlyRemovesIt(t *testing.T) {
	got := template.Merge(map[string]any{"a": "x"}, map[string]any{"a": nil, "b": nil})

	assert.Equal(t, map[string]any{}, got, "a null for a key that is not there is nothing")
}

// merge() copies both maps, so what it costs follows their size: a template of a patch or a revert
// cannot get around the cost limit by merging what .self holds.
func TestMergeCostFollowsTheSizeOfTheMaps(t *testing.T) {
	r := &fakeResolver{}
	e, err := template.New(template.Config{Resolver: r, CostLimit: 200})
	require.NoError(t, err)
	big := map[string]any{}
	for i := 0; i < 500; i++ {
		big[fmt.Sprintf("k%d", i)] = "v"
	}
	small := map[string]any{"a": "b"}

	_, errSmall := e.Eval(context.Background(), `merge(.self, {"x": 1})`, template.Vars{template.VarSelf: small})
	_, errBig := e.Eval(context.Background(), `merge(.self, {"x": 1})`, template.Vars{template.VarSelf: big})

	assert.NoError(t, errSmall)
	require.Error(t, errBig)
	assert.Contains(t, errBig.Error(), "cost")
}

func TestMergeFunctionInCEL(t *testing.T) {
	ctx := context.Background()
	vars := template.Vars{template.VarSelf: map[string]any{"rule": map[string]any{"matches": []any{"m"}, "filters": []any{"f"}}}}

	added := evalWith(t, ctx, `merge(.self.rule, {"filters": [1]})`, vars)
	removed := evalWith(t, ctx, `merge(.self.rule, {"filters": null})`, vars)
	mapped := evalWith(t, ctx, `[.self.rule].map(r, r.filters.size() > 0 ? merge(r, {"filters": []}) : r)`, vars)

	assert.Equal(t, map[string]any{"matches": []any{"m"}, "filters": []any{int64(1)}}, added)
	assert.Equal(t, map[string]any{"matches": []any{"m"}}, removed, "a null removes the key, as in a JSON merge patch")
	assert.Equal(t, []any{map[string]any{"matches": []any{"m"}, "filters": []any{}}}, mapped)
}
