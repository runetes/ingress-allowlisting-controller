package generic

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
)

// The write of a generated object must fail, and not overwrite, when the object is not in the state
// the ownership check saw: a forced apply after a read is not atomic by itself.

var policyGVR = schema.GroupVersionResource{Group: "security.istio.io", Version: "v1", Resource: "authorizationpolicies"}

func writeFixture(t *testing.T) (*generateReconciler, *dynamicfake.FakeDynamicClient, output, *unstructured.Unstructured) {
	t.Helper()
	scheme := runtime.NewScheme()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{policyGVR: "AuthorizationPolicyList"})
	body := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"action": "ALLOW"}}}
	body.SetAPIVersion("security.istio.io/v1")
	body.SetKind("AuthorizationPolicy")
	body.SetNamespace("ns")
	body.SetName("edge")
	o := output{key: keyOf("security.istio.io/v1", "AuthorizationPolicy", "ns", "edge"), obj: body.Object}
	return &generateReconciler{manager: "allowlist-patch/.gen"}, client, o, body
}

func patched(called *[]clienttesting.PatchAction) clienttesting.ReactionFunc {
	return func(a clienttesting.Action) (bool, runtime.Object, error) {
		p := a.(clienttesting.PatchAction)
		*called = append(*called, p)
		out := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "security.istio.io/v1", "kind": "AuthorizationPolicy", "metadata": map[string]any{"name": p.GetName(), "namespace": p.GetNamespace()}}}
		return true, out, nil
	}
}

func TestANewObjectIsCreatedNotApplied(t *testing.T) {
	r, client, o, body := writeFixture(t)
	var calls []clienttesting.PatchAction
	client.PrependReactor("patch", "authorizationpolicies", patched(&calls))

	_, err := r.write(context.Background(), client.Resource(policyGVR).Namespace("ns"), o, body.DeepCopy(), nil)

	require.NoError(t, err)
	verbs := []string{}
	for _, a := range client.Actions() {
		verbs = append(verbs, a.GetVerb())
	}
	assert.Equal(t, []string{"create", "patch"}, verbs, "created, then applied")
	require.Len(t, calls, 1)
	assert.Equal(t, types.ApplyPatchType, calls[0].GetPatchType())
}

// What a create left in managedFields is dropped once the apply has the fields, so that a field the
// template drops later is removed by the next apply.
func TestTheOwnershipOfACreateIsDroppedAfterTheApply(t *testing.T) {
	r, client, o, target := ensureFixture(t)
	var calls []clienttesting.PatchAction
	client.PrependReactor("patch", "authorizationpolicies", ownershipReactor(r, &calls, nil))

	err := r.ensure(context.Background(), policyMapping(), target, o)

	require.NoError(t, err)
	require.Len(t, calls, 2)
	assert.Equal(t, types.JSONPatchType, calls[1].GetPatchType())
	assert.JSONEq(t, `[{"op":"test","path":"/metadata/resourceVersion","value":"9"},{"op":"remove","path":"/metadata/managedFields/1"}]`, string(calls[1].GetPatch()),
		"only the Update entry of the manager, at the version the apply returned")
	assert.Equal(t, "10", r.tracked[o.key].ResourceVersion, "what the cleanup left is what is recorded")
	assert.Equal(t, "10", r.written[o.key], "and what the watch ignores")
}

// A cleanup that fails after the apply must not lose track of the object the apply wrote: it exists
// and carries our labels, so the status must say so, and the next reconcile does the cleanup again.
func TestAFailedCleanupStillRecordsTheObject(t *testing.T) {
	r, client, o, target := ensureFixture(t)
	var calls []clienttesting.PatchAction
	client.PrependReactor("patch", "authorizationpolicies", ownershipReactor(r, &calls, errors.New("the API server is busy")))

	err := r.ensure(context.Background(), policyMapping(), target, o)

	require.Error(t, err, "the reconcile is tried again")
	e, recorded := r.tracked[o.key]
	require.True(t, recorded, "the object is in the status")
	assert.Equal(t, ipamv1alpha1.TrackedObjectApplied, e.State)
	assert.Equal(t, "9", r.written[o.key], "and its own write is not taken for someone else's")
}

func policyMapping() *apimeta.RESTMapping {
	return &apimeta.RESTMapping{Resource: policyGVR, Scope: apimeta.RESTScopeNamespace}
}

// ensureFixture is a reconciler that writes through a fake client, for the Gateway ns/edge.
func ensureFixture(t *testing.T) (*generateReconciler, *dynamicfake.FakeDynamicClient, output, *unstructured.Unstructured) {
	t.Helper()
	r, client, o, _ := writeFixture(t)
	r.obj = Object{Kind: KindClusterAllowListGenerate, Deps: Deps{Dynamic: client}}
	r.tracked = map[outKey]ipamv1alpha1.GeneratedObject{}
	r.written = map[outKey]string{}
	target := &unstructured.Unstructured{Object: map[string]any{}}
	target.SetAPIVersion("gateway.networking.k8s.io/v1")
	target.SetKind("Gateway")
	target.SetNamespace("ns")
	target.SetName("edge")
	return r, client, o, target
}

// ownershipReactor answers the apply with an object that holds an Update entry of the manager, at
// version 9, and the cleanup with version 10, or with cleanupErr.
func ownershipReactor(r *generateReconciler, calls *[]clienttesting.PatchAction, cleanupErr error) clienttesting.ReactionFunc {
	return func(a clienttesting.Action) (bool, runtime.Object, error) {
		p := a.(clienttesting.PatchAction)
		*calls = append(*calls, p)
		out := &unstructured.Unstructured{Object: map[string]any{}}
		out.SetAPIVersion("security.istio.io/v1")
		out.SetKind("AuthorizationPolicy")
		out.SetNamespace(p.GetNamespace())
		out.SetName(p.GetName())
		if p.GetPatchType() != types.ApplyPatchType {
			if cleanupErr != nil {
				return true, nil, cleanupErr
			}
			out.SetResourceVersion("10")
			return true, out, nil
		}
		out.SetResourceVersion("9")
		out.SetManagedFields([]metav1.ManagedFieldsEntry{
			{Manager: "other", Operation: metav1.ManagedFieldsOperationUpdate},
			{Manager: r.manager, Operation: metav1.ManagedFieldsOperationUpdate},
			{Manager: r.manager, Operation: metav1.ManagedFieldsOperationApply},
		})
		return true, out, nil
	}
}

func TestAnObjectCreatedMeanwhileIsNotOverwritten(t *testing.T) {
	r, client, o, body := writeFixture(t)
	var calls []clienttesting.PatchAction
	client.PrependReactor("patch", "authorizationpolicies", patched(&calls))
	client.PrependReactor("create", "authorizationpolicies", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewAlreadyExists(policyGVR.GroupResource(), "edge")
	})

	_, err := r.write(context.Background(), client.Resource(policyGVR).Namespace("ns"), o, body, nil)

	require.Error(t, err)
	assert.True(t, errors.Is(err, errRaced), "the reconcile is tried again, and checks whose the object is")
	assert.Empty(t, calls, "nothing is applied over the object that appeared")
}

func TestAnExistingObjectIsAppliedAtTheVersionThatWasChecked(t *testing.T) {
	r, client, o, body := writeFixture(t)
	existing := body.DeepCopy()
	existing.SetResourceVersion("7")
	var calls []clienttesting.PatchAction
	client.PrependReactor("patch", "authorizationpolicies", patched(&calls))

	_, err := r.write(context.Background(), client.Resource(policyGVR).Namespace("ns"), o, body, existing)

	require.NoError(t, err)
	require.Len(t, calls, 1)
	assert.Equal(t, types.ApplyPatchType, calls[0].GetPatchType())
	assert.Contains(t, string(calls[0].GetPatch()), `"resourceVersion":"7"`, "the apply fails when the object changed since it was read")
}

func TestAnObjectChangedMeanwhileIsNotOverwritten(t *testing.T) {
	r, client, o, body := writeFixture(t)
	existing := body.DeepCopy()
	existing.SetResourceVersion("7")
	client.PrependReactor("patch", "authorizationpolicies", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewConflict(policyGVR.GroupResource(), "edge", errors.New("the object has been modified"))
	})

	_, err := r.write(context.Background(), client.Resource(policyGVR).Namespace("ns"), o, body, existing)

	require.Error(t, err)
	assert.True(t, errors.Is(err, errRaced))
}
