package generic_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

func networkPolicyPath(ns, name string) string {
	return "/apis/networking.k8s.io/v1/namespaces/" + ns + "/networkpolicies/" + name
}

func newNetworkPolicy(t *testing.T, c client.Client, ns, name, scope string, types []netv1.PolicyType, egress []netv1.NetworkPolicyEgressRule) *netv1.NetworkPolicy {
	t.Helper()
	np := &netv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: scopeLabels(scope), Annotations: map[string]string{groupAnnotation: "office"}},
		Spec:       netv1.NetworkPolicySpec{PolicyTypes: types, Egress: egress},
	}
	create(t, c, np)
	return np
}

func getNetworkPolicy(t *testing.T, c client.Client, ns, name string) *netv1.NetworkPolicy {
	t.Helper()
	np := &netv1.NetworkPolicy{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, np))
	return np
}

// peers are the ipBlocks of cidrs, as the sample renders them.
func peers(cidrs ...string) []netv1.NetworkPolicyPeer {
	var out []netv1.NetworkPolicyPeer
	for _, c := range cidrs {
		out = append(out, netv1.NetworkPolicyPeer{IPBlock: &netv1.IPBlock{CIDR: c}})
	}
	return out
}

// TestParityNetworkPolicyPeers is P10 (networkpolicy_controller_test.go, TestReconcileNetworkPolicy,
// ...IngressType, ...BothIngressAndEgress and ...OverwriteExistingRulesWithPort): one rule per
// policy type, whose peers are the ipBlocks of the CIDRs, and the ports of the rule are kept.
func TestParityNetworkPolicyPeers(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "p10")
	setCIDRs(t, c, ns, "office", "192.168.0.0/16", "172.16.0.0/12")
	both := newNetworkPolicy(t, c, ns, "both", ns, []netv1.PolicyType{netv1.PolicyTypeIngress, netv1.PolicyTypeEgress}, nil)
	egress := newNetworkPolicy(t, c, ns, "egress", ns, []netv1.PolicyType{netv1.PolicyTypeEgress}, nil)
	ingress := newNetworkPolicy(t, c, ns, "ingress", ns, []netv1.PolicyType{netv1.PolicyTypeIngress}, nil)
	run := startController(t, generic.Options{})
	patch := loadSample(t, "networkpolicy-peers.yaml", ns)
	patchName := patch.Name
	create(t, c, patch)
	want := peers("172.16.0.0/12", "192.168.0.0/16")

	eventually(t, "the rules of the NetworkPolicies", func() error {
		for _, name := range []string{both.Name, egress.Name, ingress.Name} {
			np := getNetworkPolicy(t, c, ns, name)
			wantEgress := name != "ingress"
			wantIngress := name != "egress"
			if wantEgress != (len(np.Spec.Egress) == 1) || wantIngress != (len(np.Spec.Ingress) == 1) {
				return &mismatch{got: name + " has the wrong rules", want: "one rule per policy type"}
			}
		}
		return nil
	})
	assert.Equal(t, want, getNetworkPolicy(t, c, ns, "egress").Spec.Egress[0].To)
	assert.Equal(t, want, getNetworkPolicy(t, c, ns, "ingress").Spec.Ingress[0].From)
	assert.Equal(t, want, getNetworkPolicy(t, c, ns, "both").Spec.Egress[0].To)
	assert.Equal(t, want, getNetworkPolicy(t, c, ns, "both").Spec.Ingress[0].From)
	assert.Empty(t, getNetworkPolicy(t, c, ns, "egress").Spec.Ingress, "a policy type that is not listed gets no rule")

	// The ports a user adds to the rule are kept: the rule is re-rendered with them.
	np := getNetworkPolicy(t, c, ns, "egress")
	tcp, port := corev1.ProtocolTCP, intstr.FromInt32(443)
	np.Spec.Egress[0].Ports = []netv1.NetworkPolicyPort{{Protocol: &tcp, Port: &port}}
	mark := run.reqs.mark() // before the update: the controller may read the policy before the call returns
	require.NoError(t, c.Update(context.Background(), np))
	awaitRead(t, run.reqs, mark, networkPolicyPath(ns, "egress"))
	got := getNetworkPolicy(t, c, ns, "egress").Spec.Egress
	require.Len(t, got, 1)
	assert.Equal(t, want, got[0].To)
	require.Len(t, got[0].Ports, 1, "the port stays")
	assert.Equal(t, int32(443), got[0].Ports[0].Port.IntVal)
	eventually(t, "the rule with the port is the one recorded", func() error {
		st := patchStatus(t, c, patchName)
		for _, p := range st.Patched {
			if p.Name == "egress" && p.State == ipamv1alpha1.TrackedObjectApplied {
				return nil
			}
		}
		return &mismatch{got: "egress is not Applied", want: "Applied"}
	})

	// Where this differs from the hard-coded writer, which overwrote the rule: the user now owns the
	// list (atomic), so a change of the CIDRs is refused, not forced (#1329).
	setCIDRs(t, c, ns, "office", "192.168.0.0/16", "172.16.0.0/12", "10.0.0.0/8")
	awaitStatus(t, c, patchName, "egress is refused", func(s ipamv1alpha1.AllowListPatchStatus) bool {
		for _, p := range s.Patched {
			if p.Name == "egress" {
				return p.State == ipamv1alpha1.TrackedObjectConflict
			}
		}
		return false
	})
	assert.Equal(t, want, getNetworkPolicy(t, c, ns, "egress").Spec.Egress[0].To, "the rule is not overwritten")
}

// TestParityNetworkPolicyRuleOfAnotherManagerIsRefused is what the hard-coded writer did by
// overwriting (TestReconcileNetworkPolicyOverwriteExistingRules) as a server-side apply sees it: a
// rule another manager wrote is not replaced, the conflict is reported (#1329).
func TestParityNetworkPolicyRuleOfAnotherManagerIsRefused(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "p10c")
	setCIDRs(t, c, ns, "office", "192.168.0.0/16")
	existing := []netv1.NetworkPolicyEgressRule{{To: peers("1.1.1.1/32")}}
	newNetworkPolicy(t, c, ns, "web", ns, []netv1.PolicyType{netv1.PolicyTypeEgress}, existing)
	startController(t, generic.Options{})
	patch := loadSample(t, "networkpolicy-peers.yaml", ns)
	create(t, c, patch)

	st := awaitStatus(t, c, patch.Name, "a refused target", func(s ipamv1alpha1.AllowListPatchStatus) bool {
		return len(s.Patched) == 1 && s.Patched[0].State == ipamv1alpha1.TrackedObjectConflict
	})

	assert.Equal(t, peers("1.1.1.1/32"), getNetworkPolicy(t, c, ns, "web").Spec.Egress[0].To, "the rule of the other manager is not replaced")
	assert.NotEmpty(t, st.Conditions)
	eventually(t, "the conflict Event", func() error {
		if len(eventsOf(t, c, ns, "web", generic.ReasonPatchConflict)) == 0 {
			return &mismatch{got: "no Event", want: "an Event"}
		}
		return nil
	})
}

// TestParityNetworkPolicyMultipleRules is P11 (networkpolicy_controller_test.go,
// TestReconcileNetworkPolicyMultipleRulesNotRetried): a policy with more than one rule per type is
// left as it is, with a MultipleRulesNotSupported Warning Event, and nothing is retried.
func TestParityNetworkPolicyMultipleRules(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "p11")
	setCIDRs(t, c, ns, "office", "192.168.0.0/16")
	rules := []netv1.NetworkPolicyEgressRule{{To: peers("1.1.1.1/32")}, {To: peers("2.2.2.2/32")}}
	newNetworkPolicy(t, c, ns, "web", ns, []netv1.PolicyType{netv1.PolicyTypeEgress}, rules)
	run := startController(t, generic.Options{})
	mark := run.reqs.mark()
	patch := loadSample(t, "networkpolicy-peers.yaml", ns)

	create(t, c, patch)

	eventually(t, "the MultipleRulesNotSupported Event", func() error {
		evs := eventsOf(t, c, ns, "web", "MultipleRulesNotSupported")
		if len(evs) == 0 {
			return &mismatch{got: "no Event", want: "an Event"}
		}
		assert.Equal(t, corev1.EventTypeWarning, evs[0].Type)
		return nil
	})
	assert.Equal(t, rules, getNetworkPolicy(t, c, ns, "web").Spec.Egress, "the policy is left as it is")
	for _, w := range run.reqs.writesSince(mark) {
		assert.NotContains(t, w, "/networkpolicies/web", "nothing is written to the policy")
	}
	assert.Empty(t, patchStatus(t, c, patch.Name).Patched)
}
