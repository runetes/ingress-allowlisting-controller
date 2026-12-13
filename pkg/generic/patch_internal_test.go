package generic

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/types"
)

func TestContainsTellsWhetherATargetHoldsARenderedPatch(t *testing.T) {
	target := map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{"a": "1", "other": "x"}},
		"spec":     map[string]any{"ports": []any{map[string]any{"port": int64(80), "protocol": "TCP"}}, "n": float64(2)},
	}
	cases := []struct {
		name string
		want any
		held bool
	}{
		{"a field among others", map[string]any{"metadata": map[string]any{"annotations": map[string]any{"a": "1"}}}, true},
		{"another value", map[string]any{"metadata": map[string]any{"annotations": map[string]any{"a": "2"}}}, false},
		{"a missing field", map[string]any{"metadata": map[string]any{"labels": map[string]any{"a": "1"}}}, false},
		{"a list element by element, the server's defaults aside", map[string]any{"spec": map[string]any{"ports": []any{map[string]any{"port": int64(80)}}}}, true},
		{"a list of another length", map[string]any{"spec": map[string]any{"ports": []any{}}}, false},
		{"an empty list is an absent field", map[string]any{"spec": map[string]any{"egress": []any{}}}, true},
		{"an empty map is an absent field", map[string]any{"spec": map[string]any{"selector": map[string]any{}}}, true},
		{"a null for a key that is not there (mode Update removes keys with it)", map[string]any{"metadata": map[string]any{"annotations": map[string]any{"gone": nil}}}, true},
		{"a null for a key that is there", map[string]any{"metadata": map[string]any{"annotations": map[string]any{"a": nil}}}, false},
		{"a null under a map that is not there", map[string]any{"metadata": map[string]any{"labels": map[string]any{"x": nil}}}, true},
		{"numbers whatever their type", map[string]any{"spec": map[string]any{"n": int64(2)}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.held, contains(target, tc.want))
		})
	}
}

func TestFieldManagerNamesThePatchObject(t *testing.T) {
	assert.Equal(t, "allowlist-patch/web.allow", FieldManager(KindAllowListPatch, types.NamespacedName{Namespace: "web", Name: "allow"}))
	assert.Equal(t, "allowlist-patch/.allow", FieldManager(KindClusterAllowListPatch, types.NamespacedName{Name: "allow"}),
		"a cluster kind has no namespace, and cannot collide with a namespaced one")
}

func TestFieldManagerStaysWithinWhatTheAPIServerAccepts(t *testing.T) {
	long := types.NamespacedName{Namespace: strings.Repeat("n", 63), Name: strings.Repeat("a", 200)}
	other := types.NamespacedName{Namespace: strings.Repeat("n", 63), Name: strings.Repeat("a", 199) + "b"}

	got := FieldManager(KindAllowListPatch, long)

	assert.LessOrEqual(t, len(got), 128)
	assert.NotEqual(t, got, FieldManager(KindAllowListPatch, other), "two long names stay apart")
	assert.Equal(t, got, FieldManager(KindAllowListPatch, long), "and a name is always the same")
}
