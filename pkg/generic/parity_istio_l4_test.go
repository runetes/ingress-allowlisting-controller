package generic_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/controllers/writers"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

// The Istio L4 writer's scenarios (P12-P17) through the generate controller: the sample
// config/samples/parity/istio-l4-policy.yaml, a real API server and the real controller.

// l4 is a Gateway with its class and the generate object of the L4 sample, running.
type l4 struct {
	c        client.Client
	ns       string
	class    string
	gw       *unstructured.Unstructured
	generate *ipamv1alpha1.ClusterAllowListGenerate
	run      *running
}

// startL4 creates a CIDRs object, a GatewayClass served by `controller`, a Gateway naming the group
// when named, and starts the controller with the sample.
func startL4(t *testing.T, prefix, controller string, named bool) *l4 {
	t.Helper()
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, prefix)
	setCIDRs(t, c, ns, "office", "192.168.0.0/16", "10.0.0.0/8")
	class := newGatewayClass(t, c, prefix+"-class", controller)
	var annotations map[string]string
	if named {
		annotations = map[string]string{groupAnnotation: "office"}
	}
	gw := newGateway(t, c, ns, "edge", ns, class, annotations)
	run := startController(t, generic.Options{})
	g := loadGenerate(t, "istio-l4-policy.yaml", ns)
	create(t, c, g)
	return &l4{c: c, ns: ns, class: class, gw: gw, generate: g, run: run}
}

// TestParityL4Policy is P13 (writers/istio_l4_test.go): the AuthorizationPolicy is named after
// the Gateway, ALLOWs the remoteIpBlocks, targets the Gateway, and the Gateway owns it as its
// controller.
func TestParityL4Policy(t *testing.T) {
	s := startL4(t, "p13", istioClass, true)

	p := awaitPolicy(t, s.c, s.ns, "edge")

	assert.Equal(t, "ALLOW", nested(t, p, "spec", "action"))
	assert.Equal(t, []any{"10.0.0.0/8", "192.168.0.0/16"}, remoteIPBlocks(t, p), "sorted, as the writer sends them")
	targets, _, _ := unstructured.NestedSlice(p.Object, "spec", "targetRefs")
	assert.Equal(t, []any{map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": "edge"}}, targets)
	owners := p.GetOwnerReferences()
	require.Len(t, owners, 1)
	assert.Equal(t, metav1.OwnerReference{
		APIVersion: "gateway.networking.k8s.io/v1", Kind: "Gateway", Name: "edge", UID: s.gw.GetUID(),
		Controller: new(true), BlockOwnerDeletion: new(true),
	}, owners[0], "what ctrl.SetControllerReference writes")
}

func nested(t *testing.T, o *unstructured.Unstructured, fields ...string) any {
	t.Helper()
	v, found, err := unstructured.NestedFieldNoCopy(o.Object, fields...)
	require.NoError(t, err)
	require.True(t, found, "%v", fields)
	return v
}

// TestParityL4ClassSelectsWriter is P12 (gateway_controller_test.go): the policy is for the
// Gateways whose GatewayClass is served by Istio, and goes when the class does.
func TestParityL4ClassSelectsWriter(t *testing.T) {
	c := apiClient(t)
	installKinds(t)
	ns := newTestNamespace(t, c, "p12")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	istio := newGatewayClass(t, c, "p12-istio", istioClass)
	other := newGatewayClass(t, c, "p12-other", "example.com/other-controller")
	annotations := map[string]string{groupAnnotation: "office"}
	newGateway(t, c, ns, "with-istio", ns, istio, annotations)
	newGateway(t, c, ns, "with-other", ns, other, annotations)
	newGateway(t, c, ns, "no-class", ns, "missing-class", annotations)
	run := startController(t, generic.Options{})
	create(t, c, loadGenerate(t, "istio-l4-policy.yaml", ns))

	awaitPolicy(t, c, ns, "with-istio")
	awaitLooked(t, run, ns)
	assert.ElementsMatch(t, []string{"with-istio"}, policiesOf(t, c, ns), "another controller's class and a class that does not exist get nothing")

	// The class goes: the Gateway is looked at again (the class is read at reconcile, not watched).
	require.NoError(t, c.Delete(context.Background(), object(gatewayClassGVK, "", istio, nil, nil, nil)))
	gw := object(gatewayGVK, ns, "with-istio", nil, nil, nil)
	updateObject(t, c, gw, func(g *unstructured.Unstructured) {
		g.SetAnnotations(map[string]string{groupAnnotation: "office", "touched": "1"})
	})

	awaitNoPolicy(t, c, ns, "with-istio")
}

// awaitLooked waits until the controller has looked at the Gateways of the namespace, and had time
// to act on what it found.
func awaitLooked(t *testing.T, run *running, ns string) {
	t.Helper()
	awaitRead(t, run.reqs, 0, "/apis/gateway.networking.k8s.io/v1/namespaces/"+ns+"/gateways/with-other")
}

// TestParityOwnershipLabels is P14 (writers/ownership_test.go): the objects carry the labels of the
// writers, with the values the writers compute, plus the generator.
func TestParityOwnershipLabels(t *testing.T) {
	s := startL4(t, "p14", istioClass, true)

	p := awaitPolicy(t, s.c, s.ns, "edge")

	const prefix = "ipam.runetes.dev"
	assert.Equal(t, map[string]string{
		"app.kubernetes.io/managed-by":      managedBy,
		writers.OwnerKindLabel(prefix):      "Gateway",
		writers.OwnerNamespaceLabel(prefix): writers.LabelSafe(s.ns),
		writers.OwnerNameLabel(prefix):      "edge",
		generic.GeneratorLabel(prefix):      "c-" + s.generate.Name,
	}, p.GetLabels())
	assert.Equal(t, writers.OwnerKindLabel(prefix), generic.OwnerKindLabel(prefix), "the keys are the writers'")
	assert.Equal(t, writers.OwnerNamespaceLabel(prefix), generic.OwnerNamespaceLabel(prefix))
	assert.Equal(t, writers.OwnerNameLabel(prefix), generic.OwnerNameLabel(prefix))
}

// TestParityConflictNotAdopted is P15 (not_managed_test.go): a policy of the name that exists
// without our labels is not overwritten: an AllowlistPolicyConflict Warning Event on the Gateway,
// no error, the Conflict condition, and it is written once the other policy is gone.
func TestParityConflictNotAdopted(t *testing.T) {
	c := apiClient(t)
	installKinds(t)
	ns := newTestNamespace(t, c, "p15")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	class := newGatewayClass(t, c, "p15-class", istioClass)
	gw := newGateway(t, c, ns, "edge", ns, class, map[string]string{groupAnnotation: "office"})
	foreign := object(policyGVK, ns, "edge", map[string]string{"owner": "somebody-else"}, nil, map[string]any{"action": "DENY"})
	create(t, c, foreign)
	run := startController(t, generic.Options{})
	g := loadGenerate(t, "istio-l4-policy.yaml", ns)

	create(t, c, g)

	eventually(t, "the AllowlistPolicyConflict Event", func() error {
		if len(eventsOf(t, c, ns, "edge", "AllowlistPolicyConflict")) == 0 {
			return &mismatch{got: "no Event", want: "an Event"}
		}
		return nil
	})
	evs := eventsOf(t, c, ns, "edge", "AllowlistPolicyConflict")
	assert.Equal(t, corev1.EventTypeWarning, evs[0].Type)
	assert.Equal(t, "Gateway", evs[0].Regarding.Kind, "the Event is about the target")
	st := awaitGenerateStatus(t, c, g.Name, "the conflict is recorded", func(s ipamv1alpha1.AllowListGenerateStatus) bool {
		return len(s.Generated) == 1 && s.Generated[0].State == ipamv1alpha1.TrackedObjectConflict
	})
	assert.True(t, hasCondition(st.Conditions, ipamv1alpha1.ConditionConflict, metav1.ConditionTrue))
	assert.False(t, hasCondition(st.Conditions, ipamv1alpha1.ConditionReady, metav1.ConditionTrue), "not Ready while an object is refused")
	assert.Equal(t, "DENY", nested(t, policy(t, c, ns, "edge"), "spec", "action"), "the other policy is left as it is")
	assert.Equal(t, string(policy(t, c, ns, "edge").GetUID()), st.Generated[0].UID, "the entry names the object in the way")

	// The Gateway changes: the controller looks again, and neither writes nor repeats the Event.
	mark := run.reqs.mark()
	updateObject(t, c, gw, func(g *unstructured.Unstructured) { g.SetLabels(map[string]string{"parity-test": ns, "touched": "1"}) })
	awaitRead(t, run.reqs, mark, "/apis/gateway.networking.k8s.io/v1/namespaces/"+ns+"/gateways/edge")
	for _, w := range run.reqs.writesSince(mark) {
		assert.NotContains(t, w, "authorizationpolicies", "a refusal is not retried with writes")
	}
	assert.Len(t, eventsOf(t, c, ns, "edge", "AllowlistPolicyConflict"), 1, "one Event, not one per reconcile")

	require.NoError(t, c.Delete(context.Background(), foreign))
	awaitStatusOf(t, c, g.Name, "the policy is written once the way is free", func(s ipamv1alpha1.AllowListGenerateStatus) bool {
		return len(s.Generated) == 1 && s.Generated[0].State == ipamv1alpha1.TrackedObjectApplied
	})
	assert.Equal(t, "ALLOW", nested(t, awaitPolicy(t, c, ns, "edge"), "spec", "action"))
}

func awaitStatusOf(t *testing.T, c client.Client, name, what string, check func(ipamv1alpha1.AllowListGenerateStatus) bool) ipamv1alpha1.AllowListGenerateStatus {
	t.Helper()
	return awaitGenerateStatus(t, c, name, what, check)
}

func hasCondition(conds []metav1.Condition, typ string, status metav1.ConditionStatus) bool {
	for _, c := range conds {
		if c.Type == typ {
			return c.Status == status
		}
	}
	return false
}

// TestParityL4AnnotationRemovedDeletes is P16 (gateway_controller_test.go): a Gateway that loses
// its group annotation loses its policy.
func TestParityL4AnnotationRemovedDeletes(t *testing.T) {
	s := startL4(t, "p16", istioClass, true)
	awaitPolicy(t, s.c, s.ns, "edge")

	updateObject(t, s.c, s.gw, func(g *unstructured.Unstructured) { g.SetAnnotations(nil) })

	awaitNoPolicy(t, s.c, s.ns, "edge")
	awaitGenerateStatus(t, s.c, s.generate.Name, "nothing is generated", func(st ipamv1alpha1.AllowListGenerateStatus) bool {
		return len(st.Generated) == 0 && st.Outputs == 0 && st.MatchedTargets == 0
	})
}

// TestParityOutputDriftRepaired is P17 (gateway_controller_test.go): a policy someone deleted or
// changed is written again, because the generate controller watches what it generates.
func TestParityOutputDriftRepaired(t *testing.T) {
	s := startL4(t, "p17", istioClass, true)
	original := awaitPolicy(t, s.c, s.ns, "edge")

	updateObject(t, s.c, original, func(p *unstructured.Unstructured) {
		require.NoError(t, unstructured.SetNestedField(p.Object, "DENY", "spec", "action"))
	})
	eventually(t, "the edited policy is repaired", func() error {
		if got := nested(t, policy(t, s.c, s.ns, "edge"), "spec", "action"); got != "ALLOW" {
			return &mismatch{got: got.(string), want: "ALLOW"}
		}
		return nil
	})

	require.NoError(t, s.c.Delete(context.Background(), policy(t, s.c, s.ns, "edge")))
	again := awaitPolicy(t, s.c, s.ns, "edge")
	assert.NotEqual(t, original.GetUID(), again.GetUID(), "a new object")
	assert.Equal(t, []any{"10.0.0.0/8", "192.168.0.0/16"}, remoteIPBlocks(t, again))
}
