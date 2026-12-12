package generic

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	dcrreconcile "github.com/runetes/dynamic-controller-runtime/pkg/reconcile"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/resolvers"
)

// A change of a CIDRs object whose targets cannot be listed must not be dropped: the targets the
// object patched are reconciled, because a stale allowlist is the failure that matters.
func TestMapCIDRsFallsBackToTheTrackedTargetsWhenListingFails(t *testing.T) {
	old := listBackoff
	listBackoff = wait.Backoff{Duration: time.Millisecond, Steps: 3}
	t.Cleanup(func() { listBackoff = old })

	gvk := schema.GroupVersionKind{Group: "networking.k8s.io", Version: "v1", Kind: "Ingress"}
	mapper := apimeta.NewDefaultRESTMapper(nil)
	mapper.Add(gvk, apimeta.RESTScopeNamespace)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"}: "IngressList"})
	lists := 0
	dyn.PrependReactor("list", "ingresses", func(clienttesting.Action) (bool, runtime.Object, error) {
		lists++
		return true, nil, errors.New("the API server is away")
	})
	spec := &ipamv1alpha1.AllowListPatchSpec{}
	spec.Patch.Raw = []byte(`{}`)
	obj := Object{
		Kind: KindClusterAllowListPatch, Key: types.NamespacedName{Name: "p"}, Target: gvk, Patch: spec,
		Source: &ipamv1alpha1.ClusterAllowListPatch{ObjectMeta: metav1.ObjectMeta{Name: "p"}, Status: ipamv1alpha1.AllowListPatchStatus{
			Patched: []ipamv1alpha1.PatchedObject{
				{TrackedObject: ipamv1alpha1.TrackedObject{Namespace: "b", Name: "web", UID: "2"}, State: ipamv1alpha1.TrackedObjectApplied},
				{TrackedObject: ipamv1alpha1.TrackedObject{Namespace: "a", Name: "web", UID: "1"}, State: ipamv1alpha1.TrackedObjectApplied},
			},
		}},
		Deps: Deps{Dynamic: dyn, Mapper: mapper},
	}
	r := newPatchReconciler(PatchConfig{CIDRs: CIDRSource{Resolver: &resolvers.CidrResolver{AnnotationPrefix: resolvers.DefaultPrefix}}}, obj)
	changed := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "office"}}

	got := r.mapCIDRs(false)(context.Background(), changed)

	require.Greater(t, lists, 1, "the list is tried again first")
	assert.Equal(t, []dcrreconcile.Request{
		{NamespacedName: types.NamespacedName{Namespace: "a", Name: "web"}},
		{NamespacedName: types.NamespacedName{Namespace: "b", Name: "web"}},
	}, got)
}
