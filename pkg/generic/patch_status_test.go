package generic_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

func patchedNames(s ipamv1alpha1.AllowListPatchStatus) []string {
	var out []string
	for _, p := range s.Patched {
		out = append(out, p.Name)
	}
	return out
}

func entryOf(t *testing.T, s ipamv1alpha1.AllowListPatchStatus, name string) ipamv1alpha1.PatchedObject {
	t.Helper()
	for _, p := range s.Patched {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("status.patched has no %s: %v", name, patchedNames(s))
	return ipamv1alpha1.PatchedObject{}
}

func removeGroupAnnotation(t *testing.T, c client.Client, ns, name string) {
	t.Helper()
	ing := getIngress(t, c, ns, name)
	delete(ing.Annotations, groupAnnotation)
	require.NoError(t, c.Update(context.Background(), ing))
}

func setGroupAnnotation(t *testing.T, c client.Client, ns, name, group string) {
	t.Helper()
	ing := getIngress(t, c, ns, name)
	if ing.Annotations == nil {
		ing.Annotations = map[string]string{}
	}
	ing.Annotations[groupAnnotation] = group
	require.NoError(t, c.Update(context.Background(), ing))
}

func TestStatusListsThePatchedObjectsAfterCreate(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "st-create")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	ing := newIngress(t, c, ns, "web", ns, map[string]string{groupAnnotation: "office"})
	startController(t, generic.Options{})
	patch := loadSample(t, "ingress-whitelist.yaml", ns)

	create(t, c, patch)

	st := awaitStatus(t, c, patch.Name, "web is patched", func(s ipamv1alpha1.AllowListPatchStatus) bool { return len(s.Patched) == 1 })
	e := entryOf(t, st, "web")
	got := getIngress(t, c, ns, "web")
	assert.Equal(t, "networking.k8s.io/v1", e.APIVersion)
	assert.Equal(t, "Ingress", e.Kind)
	assert.Equal(t, ns, e.Namespace)
	assert.Equal(t, string(ing.UID), e.UID)
	assert.Equal(t, ipamv1alpha1.TrackedObjectApplied, e.State)
	assert.Regexp(t, `^[0-9a-f]{64}$`, e.Hash)
	assert.NotNil(t, e.LastApplied)
	assert.Equal(t, got.ResourceVersion, e.ResourceVersion, "the version after the last write")
	assert.EqualValues(t, 1, st.MatchedTargets)
	assert.EqualValues(t, 1, st.Outputs)
	assert.Equal(t, patchGeneration(t, c, patch.Name), st.ObservedGeneration)
	ready := apimeta.FindStatusCondition(st.Conditions, ipamv1alpha1.ConditionReady)
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionTrue, ready.Status)
	assert.Nil(t, apimeta.FindStatusCondition(st.Conditions, ipamv1alpha1.ConditionConflict))
}

func patchGeneration(t *testing.T, c client.Client, name string) int64 {
	t.Helper()
	p := &ipamv1alpha1.ClusterAllowListPatch{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: name}, p))
	return p.Generation
}

func TestStatusFollowsTargetsAddedAndRemoved(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "st-add")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	newIngress(t, c, ns, "b", ns, map[string]string{groupAnnotation: "office"})
	startController(t, generic.Options{})
	patch := loadSample(t, "ingress-whitelist.yaml", ns)
	create(t, c, patch)
	awaitStatus(t, c, patch.Name, "b is patched", func(s ipamv1alpha1.AllowListPatchStatus) bool { return len(s.Patched) == 1 })

	a := newIngress(t, c, ns, "a", ns, map[string]string{groupAnnotation: "office"})

	st := awaitStatus(t, c, patch.Name, "a and b", func(s ipamv1alpha1.AllowListPatchStatus) bool { return len(s.Patched) == 2 })
	assert.Equal(t, []string{"a", "b"}, patchedNames(st), "listed in name order")
	assert.EqualValues(t, 2, st.MatchedTargets)
	assert.EqualValues(t, 2, st.Outputs)

	require.NoError(t, c.Delete(context.Background(), a))

	st = awaitStatus(t, c, patch.Name, "only b", func(s ipamv1alpha1.AllowListPatchStatus) bool { return len(s.Patched) == 1 })
	assert.Equal(t, []string{"b"}, patchedNames(st))
	assert.EqualValues(t, 1, st.MatchedTargets)
	assert.EqualValues(t, 1, st.Outputs)
}

func TestStatusReportsAConflictAndClearsIt(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "st-conflict")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	// Another manager already owns the field the patch sets, with another value.
	newIngress(t, c, ns, "web", ns, map[string]string{groupAnnotation: "office", whitelistAnnotation: "1.1.1.1/32"})
	startController(t, generic.Options{})
	patch := loadSample(t, "ingress-whitelist.yaml", ns)

	create(t, c, patch)

	st := awaitStatus(t, c, patch.Name, "web is refused", func(s ipamv1alpha1.AllowListPatchStatus) bool {
		return len(s.Patched) == 1 && s.Patched[0].State == ipamv1alpha1.TrackedObjectConflict
	})
	assert.Equal(t, "1.1.1.1/32", whitelistOf(t, c, ns, "web"), "a conflict changes nothing")
	conflict := apimeta.FindStatusCondition(st.Conditions, ipamv1alpha1.ConditionConflict)
	require.NotNil(t, conflict)
	assert.Equal(t, metav1.ConditionTrue, conflict.Status)
	assert.Contains(t, conflict.Message, ns+"/web")
	assert.Equal(t, metav1.ConditionFalse, apimeta.FindStatusCondition(st.Conditions, ipamv1alpha1.ConditionReady).Status)
	assert.EqualValues(t, 0, st.Outputs, "nothing is written")
	assert.Empty(t, entryOf(t, st, "web").Hash, "the refused output is not recorded as written")
	eventually(t, "the conflict Event", func() error {
		evs := eventsOf(t, c, ns, "web", generic.ReasonPatchConflict)
		if len(evs) == 0 {
			return &mismatch{got: "no Event", want: "an Event"}
		}
		assert.Equal(t, "Warning", evs[0].Type)
		return nil
	})

	// The other manager lets go of the field: the next look applies the patch.
	ing := getIngress(t, c, ns, "web")
	delete(ing.Annotations, whitelistAnnotation)
	require.NoError(t, c.Update(context.Background(), ing))

	st = awaitStatus(t, c, patch.Name, "web is applied", func(s ipamv1alpha1.AllowListPatchStatus) bool {
		return len(s.Patched) == 1 && s.Patched[0].State == ipamv1alpha1.TrackedObjectApplied
	})
	assert.Equal(t, "10.0.0.0/8", whitelistOf(t, c, ns, "web"))
	assert.Nil(t, apimeta.FindStatusCondition(st.Conditions, ipamv1alpha1.ConditionConflict))
	assert.Equal(t, metav1.ConditionTrue, apimeta.FindStatusCondition(st.Conditions, ipamv1alpha1.ConditionReady).Status)
}

// The migration page says a value the legacy writer wrote, which differs from the patch, is a
// Conflict while the writer's field manager owns the field; once it lets go the patch writes it.
func TestPatchConflictsWithTheFieldTheLegacyManagerOwns(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "st-legacy")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	newIngress(t, c, ns, "web", ns, map[string]string{groupAnnotation: "office"})
	legacy := func(annotations map[string]any) {
		ing := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "networking.k8s.io/v1", "kind": "Ingress",
			"metadata": map[string]any{"namespace": ns, "name": "web", "annotations": annotations},
		}}
		body, err := ing.MarshalJSON()
		require.NoError(t, err)
		require.NoError(t, c.Patch(context.Background(), ing, client.RawPatch(types.ApplyPatchType, body), client.FieldOwner("ingress-allowlisting-controller")))
	}
	legacy(map[string]any{whitelistAnnotation: "1.1.1.1/32"}) // the last write of the hard-coded writer
	startController(t, generic.Options{})
	patch := loadSample(t, "ingress-whitelist.yaml", ns)

	create(t, c, patch)

	awaitStatus(t, c, patch.Name, "web is refused", func(s ipamv1alpha1.AllowListPatchStatus) bool {
		return len(s.Patched) == 1 && s.Patched[0].State == ipamv1alpha1.TrackedObjectConflict
	})
	assert.Equal(t, "1.1.1.1/32", whitelistOf(t, c, ns, "web"))

	legacy(nil) // the writer's manager lets go of the field

	awaitWhitelist(t, c, ns, "web", "10.0.0.0/8")
}

func TestRevertRemovesTheFieldsWhenTheTargetNoLongerMatches(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "st-revert")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	newIngress(t, c, ns, "web", ns, map[string]string{groupAnnotation: "office"})
	startController(t, generic.Options{})
	patch := loadSample(t, "ingress-whitelist.yaml", ns)
	patch.Spec.OnRemoval = ipamv1alpha1.OnRemovalRevert
	create(t, c, patch)
	awaitWhitelist(t, c, ns, "web", "10.0.0.0/8")

	removeGroupAnnotation(t, c, ns, "web")

	awaitWhitelist(t, c, ns, "web", "")
	st := awaitStatus(t, c, patch.Name, "web is reverted", func(s ipamv1alpha1.AllowListPatchStatus) bool {
		return len(s.Patched) == 1 && s.Patched[0].State == ipamv1alpha1.TrackedObjectReverted
	})
	assert.EqualValues(t, 0, st.MatchedTargets)
	assert.EqualValues(t, 0, st.Outputs)
	assert.Empty(t, entryOf(t, st, "web").Hash)

	setGroupAnnotation(t, c, ns, "web", "office")

	awaitWhitelist(t, c, ns, "web", "10.0.0.0/8")
	awaitStatus(t, c, patch.Name, "web is applied again", func(s ipamv1alpha1.AllowListPatchStatus) bool {
		return len(s.Patched) == 1 && s.Patched[0].State == ipamv1alpha1.TrackedObjectApplied
	})
}

func TestRevertOnDeleteRemovesTheFieldsOfTheRecordedObjectsOnly(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "st-delete")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	newIngress(t, c, ns, "a", ns, map[string]string{groupAnnotation: "office"})
	newIngress(t, c, ns, "b", ns, map[string]string{groupAnnotation: "office"})
	// Not matched, and its allowlist was written by someone else: not the patch's to remove.
	newIngress(t, c, ns, "c", ns, map[string]string{whitelistAnnotation: "9.9.9.9/32"})
	startController(t, generic.Options{})
	patch := loadSample(t, "ingress-whitelist.yaml", ns)
	patch.Spec.OnRemoval = ipamv1alpha1.OnRemovalRevert
	create(t, c, patch)
	awaitWhitelist(t, c, ns, "a", "10.0.0.0/8")
	awaitWhitelist(t, c, ns, "b", "10.0.0.0/8")

	require.NoError(t, c.Delete(context.Background(), patch))

	awaitWhitelist(t, c, ns, "a", "")
	awaitWhitelist(t, c, ns, "b", "")
	assert.Equal(t, "9.9.9.9/32", whitelistOf(t, c, ns, "c"))
}

func TestRetainLeavesTheFieldsWhenThePatchIsDeleted(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "st-retain")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	newIngress(t, c, ns, "web", ns, map[string]string{groupAnnotation: "office"})
	run := startController(t, generic.Options{})
	patch := loadSample(t, "ingress-whitelist.yaml", ns)
	create(t, c, patch)
	awaitWhitelist(t, c, ns, "web", "10.0.0.0/8")
	mark := run.reqs.mark()

	require.NoError(t, c.Delete(context.Background(), patch))
	eventually(t, "the controller of the patch is stopped", func() error {
		if len(run.sup.Running()) != 0 {
			return &mismatch{got: "running", want: "stopped"}
		}
		return nil
	})

	assert.Equal(t, "10.0.0.0/8", whitelistOf(t, c, ns, "web"), "the fail-closed default keeps the allowlist")
	for _, w := range run.reqs.writesSince(mark) {
		assert.NotContains(t, w, "/ingresses/web")
	}
}

// TestStatusSurvivesARestartAndCleanupReadsIt: the new controller finds what the previous one
// recorded, writes nothing for it, and on the deletion of the patch reverts exactly the recorded
// objects.
func TestStatusSurvivesARestartAndCleanupReadsIt(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "st-restart")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	newIngress(t, c, ns, "a", ns, map[string]string{groupAnnotation: "office"})
	newIngress(t, c, ns, "b", ns, map[string]string{groupAnnotation: "office"})
	newIngress(t, c, ns, "c", ns, map[string]string{whitelistAnnotation: "9.9.9.9/32"})
	first := startController(t, generic.Options{})
	patch := loadSample(t, "ingress-whitelist.yaml", ns)
	patch.Spec.OnRemoval = ipamv1alpha1.OnRemovalRevert
	create(t, c, patch)
	before := awaitStatus(t, c, patch.Name, "a and b", func(s ipamv1alpha1.AllowListPatchStatus) bool { return len(s.Patched) == 2 })
	awaitStable(t, c, patch.Name)
	version := patchVersion(t, c, patch.Name)
	first.stop(t)

	second := startController(t, generic.Options{})
	eventually(t, "the new controller runs the patch", func() error {
		if len(second.sup.Running()) != 1 {
			return &mismatch{got: "not running", want: "running"}
		}
		return nil
	})
	awaitRead(t, second.reqs, 0, ingressPath(ns, "a"))
	awaitRead(t, second.reqs, 0, ingressPath(ns, "b"))

	assert.Equal(t, version, patchVersion(t, c, patch.Name), "the status is what the new controller would write: nothing is written")
	assert.Equal(t, before.Patched, patchStatus(t, c, patch.Name).Patched)
	for _, w := range second.reqs.writesSince(0) {
		assert.NotContains(t, w, "/ingresses/", "the targets are in place: nothing is written to them")
	}

	require.NoError(t, c.Delete(context.Background(), patch))

	awaitWhitelist(t, c, ns, "a", "")
	awaitWhitelist(t, c, ns, "b", "")
	assert.Equal(t, "9.9.9.9/32", whitelistOf(t, c, ns, "c"), "only the recorded objects are reverted")
}

func patchVersion(t *testing.T, c client.Client, name string) string {
	t.Helper()
	p := &ipamv1alpha1.ClusterAllowListPatch{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: name}, p))
	return p.ResourceVersion
}

// awaitStable waits until the patch object stops changing.
func awaitStable(t *testing.T, c client.Client, name string) {
	t.Helper()
	last := ""
	stable := 0
	eventually(t, "the patch object settles", func() error {
		v := patchVersion(t, c, name)
		if v == last {
			stable++
		} else {
			last, stable = v, 0
		}
		if stable < 10 {
			return &mismatch{got: "changing", want: "stable"}
		}
		return nil
	})
}

func TestStatusIsCappedAndTheObjectsPastTheCapAreStillReverted(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "st-cap")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	for _, name := range []string{"a", "b", "c"} {
		newIngress(t, c, ns, name, ns, map[string]string{groupAnnotation: "office"})
	}
	startController(t, generic.Options{MaxTracked: 2})
	patch := loadSample(t, "ingress-whitelist.yaml", ns)
	patch.Spec.OnRemoval = ipamv1alpha1.OnRemovalRevert
	create(t, c, patch)

	st := awaitStatus(t, c, patch.Name, "three outputs", func(s ipamv1alpha1.AllowListPatchStatus) bool { return s.Outputs == 3 })

	assert.Equal(t, []string{"a", "b"}, patchedNames(st), "the first two are listed")
	assert.EqualValues(t, 3, st.MatchedTargets, "the counts see them all")
	truncated := apimeta.FindStatusCondition(st.Conditions, ipamv1alpha1.ConditionStatusTruncated)
	require.NotNil(t, truncated)
	assert.Equal(t, metav1.ConditionTrue, truncated.Status)

	require.NoError(t, c.Delete(context.Background(), patch))

	for _, name := range []string{"a", "b", "c"} {
		awaitWhitelist(t, c, ns, name, "")
	}
}

func TestANamespacedPatchActsOnlyInItsOwnNamespace(t *testing.T) {
	c := apiClient(t)
	own := newTestNamespace(t, c, "st-own")
	other := newTestNamespace(t, c, "st-other")
	scope := own
	for _, ns := range []string{own, other} {
		setCIDRs(t, c, ns, "office", "10.0.0.0/8")
		newIngress(t, c, ns, "web", scope, map[string]string{groupAnnotation: "office"})
	}
	startController(t, generic.Options{})
	sample := loadSample(t, "ingress-whitelist.yaml", scope)
	patch := &ipamv1alpha1.AllowListPatch{
		ObjectMeta: metav1.ObjectMeta{Namespace: own, Name: "whitelist"},
		Spec:       sample.Spec,
	}

	create(t, c, patch)

	awaitWhitelist(t, c, own, "web", "10.0.0.0/8")
	st := &ipamv1alpha1.AllowListPatch{}
	eventually(t, "the patch lists web", func() error {
		require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: own, Name: "whitelist"}, st))
		if len(st.Status.Patched) != 1 {
			return &mismatch{got: "other", want: "one"}
		}
		return nil
	})
	assert.Empty(t, whitelistOf(t, c, other, "web"), "a namespaced patch writes only in its own namespace")
}

func TestAnInvalidExpressionIsReportedAndFixedByAnEdit(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "st-invalid")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	newIngress(t, c, ns, "web", ns, map[string]string{groupAnnotation: "office"})
	startController(t, generic.Options{})
	patch := loadSample(t, "ingress-whitelist.yaml", ns)
	patch.Spec.Patch.Raw = []byte(`{"metadata":{"annotations":{"nginx.ingress.kubernetes.io/whitelist-source-range":"join(.nothing, \",\")"}}}`)

	create(t, c, patch)

	st := awaitStatus(t, c, patch.Name, "the Invalid condition", func(s ipamv1alpha1.AllowListPatchStatus) bool {
		return apimeta.IsStatusConditionTrue(s.Conditions, ipamv1alpha1.ConditionInvalid)
	})
	invalid := apimeta.FindStatusCondition(st.Conditions, ipamv1alpha1.ConditionInvalid)
	assert.Contains(t, invalid.Message, "nothing", "the CEL error is in the message")
	assert.Equal(t, metav1.ConditionFalse, apimeta.FindStatusCondition(st.Conditions, ipamv1alpha1.ConditionReady).Status)
	assert.Empty(t, whitelistOf(t, c, ns, "web"))

	fixed := loadSample(t, "ingress-whitelist.yaml", ns)
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: patch.Name}, patch))
	patch.Spec.Patch = fixed.Spec.Patch
	require.NoError(t, c.Update(context.Background(), patch))

	awaitWhitelist(t, c, ns, "web", "10.0.0.0/8")
	awaitStatus(t, c, patch.Name, "no Invalid condition", func(s ipamv1alpha1.AllowListPatchStatus) bool {
		return apimeta.FindStatusCondition(s.Conditions, ipamv1alpha1.ConditionInvalid) == nil &&
			apimeta.IsStatusConditionTrue(s.Conditions, ipamv1alpha1.ConditionReady)
	})
}
