package resolvers_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/resolvers"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func target(annotations map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "networking.k8s.io/v1", "kind": "Ingress",
		"metadata": map[string]any{"name": "web", "namespace": "ns", "annotations": annotations},
	}}
}

func TestFindAllGroupsReturnsOneListPerGroupInAnnotationOrder(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(extendedScheme).WithObjects(
		&ipamv1alpha1.CIDRs{ObjectMeta: v1.ObjectMeta{Name: "office", Namespace: "ns"}, Status: ipamv1alpha1.CIDRsStatus{CIDRs: []string{"10.0.0.0/8", "not-a-cidr"}}},
		&ipamv1alpha1.ClusterCIDRs{ObjectMeta: v1.ObjectMeta{Name: "akamai"}, Status: ipamv1alpha1.CIDRsStatus{CIDRs: []string{"23.0.0.0/12"}}},
	).Build()
	r := &resolvers.CidrResolver{Client: c, AnnotationPrefix: resolvers.DefaultPrefix}

	got, err := r.FindAllGroups(context.Background(), target(map[string]any{
		"ipam.runetes.dev/allowlist-group":         "office",
		"ipam.runetes.dev/cluster-allowlist-group": "akamai",
	}), nil)

	require.NoError(t, err)
	assert.Equal(t, [][]string{{"10.0.0.0/8"}, {"23.0.0.0/12"}}, got, "an invalid range is left out")
}

func TestFindAllGroupsWithoutAnnotationHasNoGroups(t *testing.T) {
	r := &resolvers.CidrResolver{Client: fake.NewClientBuilder().WithScheme(extendedScheme).Build(), AnnotationPrefix: resolvers.DefaultPrefix}

	got, err := r.FindAllGroups(context.Background(), target(map[string]any{"team": "a"}), nil)

	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestFindGroupsWithoutReportHasNoSideEffects(t *testing.T) {
	r := &resolvers.CidrResolver{Client: fake.NewClientBuilder().WithScheme(extendedScheme).Build(), AnnotationPrefix: resolvers.DefaultPrefix}
	obj := target(map[string]any{"ipam.runetes.dev/allowlist-group": "missing"})
	obj.SetNamespace("quiet-ns")

	got, err := r.FindGroups(context.Background(), obj, nil, false)

	require.NoError(t, err)
	assert.Equal(t, [][]string{{resolvers.DenyAllCIDR}}, got, "the answer is the same")
	families, err := metrics.Registry.Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() == "ingress_allowlisting_controller_missing_cidrs" {
			for _, m := range f.GetMetric() {
				for _, l := range m.GetLabel() {
					assert.False(t, l.GetName() == "namespace" && l.GetValue() == "quiet-ns", "no series")
				}
			}
		}
	}
}

func TestFindAllGroupsDeniesAllWhenNamedGroupsYieldNothing(t *testing.T) {
	r := &resolvers.CidrResolver{Client: fake.NewClientBuilder().WithScheme(extendedScheme).Build(), AnnotationPrefix: resolvers.DefaultPrefix}

	got, err := r.FindAllGroups(context.Background(), target(map[string]any{"ipam.runetes.dev/allowlist-group": "missing"}), nil)

	require.NoError(t, err)
	assert.Equal(t, [][]string{{resolvers.DenyAllCIDR}}, got, "an empty allowlist must not read as allow everyone")
}
