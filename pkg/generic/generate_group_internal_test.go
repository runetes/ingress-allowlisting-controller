package generic

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

type noResolver struct{}

func (noResolver) FindAllCIDRs(context.Context, map[string]any) ([][]string, error) { return nil, nil }

func groupedReconciler(t *testing.T, kind Kind, groupBy string) *generateReconciler {
	t.Helper()
	engine, err := template.New(template.Config{Resolver: noResolver{}, CostLimit: 1_000_000})
	require.NoError(t, err)
	obj := Object{Kind: kind, Key: types.NamespacedName{Namespace: "mine", Name: "g"}, Generate: &ipamv1alpha1.ClusterAllowListGenerateSpec{}}
	obj.Generate.GroupBy = groupBy
	return &generateReconciler{obj: obj, cfg: GenerateConfig{Engine: engine}}
}

func inNamespace(ns string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetNamespace(ns)
	return u
}

// A group never merges the targets of a namespace the object cannot write to: a namespaced object
// groups its own namespace, whatever it was given.
func TestMayGroupRefusesAnotherNamespaceForTheNamespacedKinds(t *testing.T) {
	namespaced := groupedReconciler(t, KindAllowListGenerate, "'k'")
	cluster := groupedReconciler(t, KindClusterAllowListGenerate, "'k'")

	assert.True(t, namespaced.mayGroup(inNamespace("mine")))
	assert.False(t, namespaced.mayGroup(inNamespace("other")))
	assert.False(t, namespaced.mayGroup(inNamespace("")), "a cluster-scoped target is not in a namespace of its own either")
	assert.True(t, cluster.mayGroup(inNamespace("other")))
}

func TestGroupKeysAreSortedAndWithoutDuplicates(t *testing.T) {
	for expr, want := range map[string][]string{
		`'b'`:                       {"b"},
		`['b', 'a', 'b']`:           {"a", "b"},
		`[]`:                        nil, // an empty list is "in no group", the one value that says so quietly
		`.self.metadata.name + "x"`: {"nx"},
	} {
		r := groupedReconciler(t, KindClusterAllowListGenerate, expr)
		got, problems, err := r.groupKeys(context.Background(), template.Vars{"self": map[string]any{"metadata": map[string]any{"name": "n"}}})

		require.NoError(t, err, expr)
		assert.Empty(t, problems, expr)
		if len(want) == 0 {
			assert.Empty(t, got, expr)
			continue
		}
		assert.Equal(t, want, got, expr)
	}
}

// What is not a key is a problem to report, not an error: the target is generated alone with an
// InvalidMergeKey Event, and the usable keys of a list stay.
func TestGroupKeysReportWhatIsNotAKeyWithoutFailing(t *testing.T) {
	for expr, want := range map[string][]string{
		`''`:                {},
		`null`:              {},
		`['', '']`:          {},
		`1`:                 {},
		`true`:              {},
		`{'a': 'b'}`:        {},
		`[1]`:               {},
		`['a', '']`:         {"a"},
		`['a', 1, 'b']`:     {"a", "b"},
		`.self.nope.x`:      {},
		`['a'].map(x, x)+1`: {},
	} {
		got, problems, err := groupedReconciler(t, KindClusterAllowListGenerate, expr).groupKeys(context.Background(), template.Vars{"self": map[string]any{}})

		require.NoError(t, err, expr)
		require.NotEmpty(t, problems, expr)
		assert.Contains(t, problems[0], "spec.groupBy", expr)
		assert.ElementsMatch(t, want, append([]string{}, got...), expr)
	}
}
