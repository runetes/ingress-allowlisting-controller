package generic_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/controllers/writers"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

// The Istio L7 writer's merge key (P25-P27) through the generate controller, from the sample
// config/samples/parity/istio-l7-merge.yaml: routes that carry the merge annotation and attach to
// the same Gateway are one group, generated as one policy.

const mergeAnnotation = annotationPrefix + "/merge"

// startMerge is startL7 with the sample of the merge key running.
func startMerge(t *testing.T, prefix string) *l7 {
	t.Helper()
	s := startL7(t, prefix)
	s.startSample(t)
	return s
}

// startSample starts the controller with the sample of the merge key.
func (s *l7) startSample(t *testing.T) {
	t.Helper()
	s.run = startController(t, generic.Options{})
	s.generate = loadGenerate(t, "istio-l7-merge.yaml", s.scope)
	create(t, s.c, s.generate)
}

// member creates an HTTPRoute of namespace ns, attached to the Gateway, that names a CIDRs group of
// its own (called like the route, in its namespace) holding cidrs, and carries the merge key when
// there is one.
func (s *l7) member(t *testing.T, ns, name, key string, cidrs []string, hostnames []any, extra map[string]string, rules ...any) *unstructured.Unstructured {
	t.Helper()
	setCIDRs(t, s.c, ns, name, cidrs...)
	annotations := map[string]string{groupAnnotation: name}
	if key != "" {
		annotations[mergeAnnotation] = key
	}
	for k, v := range extra {
		annotations[k] = v
	}
	return newRoute(t, s.c, ns, name, s.scope, annotations, hostnames, []any{parentRef(s.gwNS, "edge")}, rules...)
}

func mergedName(gw, key string) string { return writers.MergedPolicyName(annotationPrefix, gw, key) }

// ruleView is one rule of a policy, as the tests compare it.
type ruleView struct {
	CIDRs []string
	To    []operationView
}

type operationView struct{ Hosts, Paths []string }

func strs(t *testing.T, v any) []string {
	t.Helper()
	list, _ := v.([]any)
	var out []string
	for _, e := range list {
		s, ok := e.(string)
		require.True(t, ok, "%v", e)
		out = append(out, s)
	}
	return out
}

func rulesOfPolicy(t *testing.T, p *unstructured.Unstructured) []ruleView {
	t.Helper()
	raw, _, err := unstructured.NestedSlice(p.Object, "spec", "rules")
	require.NoError(t, err)
	var out []ruleView
	for _, r := range raw {
		rule := r.(map[string]any)
		from, _, _ := unstructured.NestedSlice(rule, "from")
		require.Len(t, from, 1)
		cidrs, _, _ := unstructured.NestedSlice(from[0].(map[string]any), "source", "remoteIpBlocks")
		view := ruleView{CIDRs: strs(t, any(cidrs))}
		tos, _, _ := unstructured.NestedSlice(rule, "to")
		for _, to := range tos {
			op, _, _ := unstructured.NestedMap(to.(map[string]any), "operation")
			view.To = append(view.To, operationView{Hosts: strs(t, op["hosts"]), Paths: strs(t, op["paths"])})
		}
		out = append(out, view)
	}
	return out
}

// TestParityMergeGroup is P25 (writers/istio_l7_merge_test.go): the routes of a merge key are one
// policy named merge.{gw}.{key}.{hash8} whose rules are ordered by CIDR set then hosts, with the
// paths compacted, and a route without hostnames left out.
func TestParityMergeGroup(t *testing.T) {
	s := startL7(t, "p25")
	nsA, nsB := newTestNamespace(t, s.c, "p25-a"), newTestNamespace(t, s.c, "p25-b")
	one, two := []string{"1.2.3.4/32"}, []string{"5.6.7.8/32"}
	host := func(h string) []any { return []any{h} }
	pathPrefix := func(p string) map[string]any { return prefixRule(p) }

	// Same CIDR set: one rule, the hosts of both routes in one operation.
	s.member(t, nsA, "same-a", "same-set", one, host("svc-a.example.com"), nil)
	s.member(t, nsB, "same-b", "same-set", one, host("svc-b.example.com"), nil)
	// Different CIDR sets never share a rule, and the rules are ordered by the set.
	s.member(t, nsB, "diff-b", "diff-sets", two, host("svc-b.example.com"), nil)
	s.member(t, nsA, "diff-a", "diff-sets", one, host("svc-a.example.com"), nil)
	// Two rules of one route on the same host: one operation, the paths collapsed.
	s.member(t, nsA, "paths", "paths", one, host("svc-a.example.com"), nil, pathPrefix("/health"), pathPrefix("/api"), pathPrefix("/api"))
	// granularity=host: no paths.
	s.member(t, nsA, "gran", "host-gran", one, host("svc-a.example.com"), map[string]string{annotationPrefix + "/granularity": "host"}, pathPrefix("/api"))
	// A host-granularity route lifts the path restriction of the host it shares with a rule route.
	s.member(t, nsA, "mixed-host", "mixed", one, host("shared.example.com"), map[string]string{annotationPrefix + "/granularity": "host"})
	s.member(t, nsB, "mixed-rule", "mixed", one, host("shared.example.com"), nil, pathPrefix("/api"))
	// The same paths on different hosts: one operation with both hosts.
	s.member(t, nsA, "root-a", "same-paths", one, host("host-a.example.com"), nil, pathPrefix("/"))
	s.member(t, nsB, "root-b", "same-paths", one, host("host-b.example.com"), nil, pathPrefix("/"))
	// A route without hostnames is left out, whatever it allows.
	s.member(t, nsA, "hosts", "hostless", one, host("svc-a.example.com"), nil)
	s.member(t, nsB, "hostless", "hostless", []string{"0.0.0.0/0"}, nil, nil)
	// A rule whose paths are all regular expressions has no Istio equivalent: it contributes nothing
	// (a policy without paths would allow the CIDRs on every path), so its group has no policy, and
	// the other rule of a route keeps its own.
	regex := map[string]any{"matches": []any{map[string]any{"path": map[string]any{"type": "RegularExpression", "value": "/c.*"}}}}
	s.member(t, nsA, "rx", "regex-only", one, host("rx.example.com"), nil, regex)
	s.member(t, nsA, "rx-mixed", "regex-mixed", one, host("rxm.example.com"), nil, regex, pathPrefix("/ok"))
	s.startSample(t)

	keys := []string{"same-set", "diff-sets", "paths", "host-gran", "mixed", "same-paths", "hostless", "regex-mixed"}
	var names []string
	for _, k := range keys {
		names = append(names, mergedName("edge", k))
	}
	awaitPolicies(t, s.c, s.gwNS, names...)
	rules := func(key string) []ruleView { return rulesOfPolicy(t, policy(t, s.c, s.gwNS, mergedName("edge", key))) }

	assert.Equal(t, []ruleView{{CIDRs: one, To: []operationView{{Hosts: []string{"svc-a.example.com", "svc-b.example.com"}}}}}, rules("same-set"),
		"same CIDR set: one rule, one operation")
	assert.Equal(t, []ruleView{
		{CIDRs: one, To: []operationView{{Hosts: []string{"svc-a.example.com"}}}},
		{CIDRs: two, To: []operationView{{Hosts: []string{"svc-b.example.com"}}}},
	}, rules("diff-sets"), "a rule per CIDR set, ordered by the set")
	assert.Equal(t, []ruleView{{CIDRs: one, To: []operationView{{Hosts: []string{"svc-a.example.com"}, Paths: []string{"/api", "/api/*", "/health", "/health/*"}}}}}, rules("paths"),
		"the paths of the rules of a host are one list, without duplicates")
	assert.Equal(t, []ruleView{{CIDRs: one, To: []operationView{{Hosts: []string{"svc-a.example.com"}}}}}, rules("host-gran"), "granularity=host: no path restriction")
	assert.Equal(t, []ruleView{{CIDRs: one, To: []operationView{{Hosts: []string{"shared.example.com"}}}}}, rules("mixed"),
		"the host-granularity route suppresses the path restriction of the host")
	assert.Equal(t, []ruleView{{CIDRs: one, To: []operationView{{Hosts: []string{"host-a.example.com", "host-b.example.com"}, Paths: []string{"/*"}}}}}, rules("same-paths"),
		"operations with the same paths are compacted")
	assert.Equal(t, []ruleView{{CIDRs: one, To: []operationView{{Hosts: []string{"svc-a.example.com"}}}}}, rules("hostless"),
		"the CIDRs of the route without hostnames are not in the policy")

	assert.Equal(t, []ruleView{{CIDRs: one, To: []operationView{{Hosts: []string{"rxm.example.com"}, Paths: []string{"/ok", "/ok/*"}}}}}, rules("regex-mixed"),
		"the regular-expression rule is left out, not widened to every path")

	p := policy(t, s.c, s.gwNS, mergedName("edge", "same-set"))
	assert.Equal(t, "ALLOW", nested(t, p, "spec", "action"))
	targets, _, _ := unstructured.NestedSlice(p.Object, "spec", "targetRefs")
	assert.Equal(t, []any{map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": "edge"}}, targets)
	assert.Empty(t, p.GetOwnerReferences(), "a group has no single owner: the controller deletes the policy when the group is empty")
	assert.Equal(t, "GROUP", p.GetLabels()[writers.OwnerNamespaceLabel(annotationPrefix)])
	assert.Equal(t, "HTTPRoute", p.GetLabels()[writers.OwnerKindLabel(annotationPrefix)])
	assert.NotEmpty(t, p.GetLabels()[generic.GeneratorLabel(annotationPrefix)])
}

// TestParityMergeHostlessGroupHasNoPolicy is the end of P25: a group whose routes are all without
// hostnames has no policy, and the one written before they lost their hostnames is deleted
// (writers/istio_l7_merge_test.go, TestApplyMerged_DeletesPolicyWhenOnlyHostlessSiblingsLeft).
func TestParityMergeHostlessGroupHasNoPolicy(t *testing.T) {
	s := startMerge(t, "p25h")
	ns := newTestNamespace(t, s.c, "p25h-a")
	route := s.member(t, ns, "web", "shared", []string{"1.2.3.4/32"}, []any{"svc.example.com"}, nil)
	awaitPolicy(t, s.c, s.gwNS, mergedName("edge", "shared"))

	updateObject(t, s.c, route, func(r *unstructured.Unstructured) {
		require.NoError(t, unstructured.SetNestedSlice(r.Object, []any{}, "spec", "hostnames"))
	})

	awaitPolicies(t, s.c, s.gwNS)
}

// TestParityInvalidMergeKey is P26 (httproute_controller_test.go): a key that is not a Kubernetes
// resource name is ignored with a Warning Event, the route renders alone, and its policy keeps
// following its CIDRs.
func TestParityInvalidMergeKey(t *testing.T) {
	s := startMerge(t, "p26")
	ns := newTestNamespace(t, s.c, "p26-a")
	route := s.member(t, ns, "my-route", "INVALID_KEY!", []string{"1.2.3.4/32"}, []any{"example.com"}, nil)
	own := writers.CrossNamespacePolicyName(annotationPrefix, ns, "edge", "my-route", nil)

	p := awaitPolicy(t, s.c, s.gwNS, own)

	assert.Equal(t, []ruleView{{CIDRs: []string{"1.2.3.4/32"}, To: []operationView{{Hosts: []string{"example.com"}}}}}, rulesOfPolicy(t, p),
		"the route gets its own policy, as without a merge key")
	var events []string
	eventually(t, "the InvalidMergeKey Event", func() error {
		events = nil
		for _, e := range eventsOf(t, s.c, ns, "my-route", "InvalidMergeKey") {
			events = append(events, e.Type+" "+e.Note)
		}
		if len(events) == 0 {
			return &mismatch{got: "none", want: "an Event"}
		}
		return nil
	})
	require.Len(t, events, 1)
	assert.Contains(t, events[0], "Warning")
	assert.Contains(t, events[0], `"INVALID_KEY!"`)
	awaitPolicies(t, s.c, s.gwNS, own) // no merged policy for an invalid merge key

	// The CIDRs change: the policy follows, the old CIDR is no longer allowed, and the key is not
	// reported again.
	setCIDRs(t, s.c, ns, "my-route", "5.6.7.8/32")
	eventually(t, "the policy follows the CIDRs", func() error {
		if got := rulesOfPolicy(t, policy(t, s.c, s.gwNS, own)); len(got) != 1 || len(got[0].CIDRs) != 1 || got[0].CIDRs[0] != "5.6.7.8/32" {
			return &mismatch{got: "an old rule", want: "5.6.7.8/32"}
		}
		return nil
	})
	assert.Len(t, eventsOf(t, s.c, ns, "my-route", "InvalidMergeKey"), 1, "one Event, not one per reconcile")

	// Fixed, the route joins its group.
	updateObject(t, s.c, route, func(r *unstructured.Unstructured) {
		a := r.GetAnnotations()
		a[mergeAnnotation] = "fixed"
		r.SetAnnotations(a)
	})
	awaitPolicies(t, s.c, s.gwNS, mergedName("edge", "fixed"))
}

// TestParityMergeLifecycle is P27 (merged_orphan_test.go, httproute_controller_test.go): the policies
// a route had of its own are deleted after the merged one is written, the last member leaving deletes
// it, and where the merged one is refused the route keeps its own.
func TestParityMergeLifecycle(t *testing.T) {
	s := startMerge(t, "p27")
	ns := newTestNamespace(t, s.c, "p27-a")
	cidrs := []string{"1.2.3.4/32"}
	own := func(route string) string {
		return writers.CrossNamespacePolicyName(annotationPrefix, ns, "edge", route, nil)
	}
	merged := mergedName("edge", "shared")

	// A route alone has its own policy.
	first := s.member(t, ns, "first", "", cidrs, []any{"first.example.com"}, nil)
	awaitPolicies(t, s.c, s.gwNS, own("first"))

	// It joins a group: the merged policy is written, then its own goes.
	updateObject(t, s.c, first, func(r *unstructured.Unstructured) {
		r.SetAnnotations(map[string]string{groupAnnotation: "first", mergeAnnotation: "shared"})
	})
	awaitPolicies(t, s.c, s.gwNS, merged)
	assert.Equal(t, []string{"first.example.com"}, rulesOfPolicy(t, policy(t, s.c, s.gwNS, merged))[0].To[0].Hosts)

	// A second member joins: the merged policy lists both.
	second := s.member(t, ns, "second", "shared", cidrs, []any{"second.example.com"}, nil)
	eventually(t, "both hosts", func() error {
		if got := rulesOfPolicy(t, policy(t, s.c, s.gwNS, merged)); len(got) != 1 || len(got[0].To[0].Hosts) != 2 {
			return &mismatch{got: "one host", want: "two"}
		}
		return nil
	})

	// The first leaves the group: it has its own policy again, and the merged one lists the second only.
	updateObject(t, s.c, first, func(r *unstructured.Unstructured) { r.SetAnnotations(map[string]string{groupAnnotation: "first"}) })
	awaitPolicies(t, s.c, s.gwNS, merged, own("first"))
	eventually(t, "only the second host", func() error {
		if got := rulesOfPolicy(t, policy(t, s.c, s.gwNS, merged)); len(got) != 1 || len(got[0].To[0].Hosts) != 1 || got[0].To[0].Hosts[0] != "second.example.com" {
			return &mismatch{got: "other hosts", want: "second.example.com"}
		}
		return nil
	})

	// The last member leaving deletes the merged policy.
	require.NoError(t, s.c.Delete(context.Background(), second))
	awaitPolicies(t, s.c, s.gwNS, own("first"))
}

// TestParityMergeRefusedKeepsOwnPolicies is the last case of P27: an object that is not ours has the
// name of the merged policy: it is not written, nothing is deleted, the route keeps its own policy
// and the group is generated once the object is gone.
func TestParityMergeRefusedKeepsOwnPolicies(t *testing.T) {
	s := startMerge(t, "p27r")
	ns := newTestNamespace(t, s.c, "p27r-a")
	merged := mergedName("edge", "protect-gateway-hostnames")
	own := writers.CrossNamespacePolicyName(annotationPrefix, ns, "edge", "web", nil)
	route := s.member(t, ns, "web", "", []string{"0.0.0.0/0"}, []any{"web.example.com"}, nil)
	awaitPolicies(t, s.c, s.gwNS, own)
	foreign := object(policyGVK, s.gwNS, merged, nil, nil, map[string]any{"action": "DENY"})
	create(t, s.c, foreign)

	updateObject(t, s.c, route, func(r *unstructured.Unstructured) {
		r.SetAnnotations(map[string]string{groupAnnotation: "web", mergeAnnotation: "protect-gateway-hostnames"})
	})

	eventually(t, "the AllowlistPolicyConflict Event", func() error {
		if len(eventsOf(t, s.c, ns, "web", generic.ReasonPolicyConflict)) == 0 {
			return &mismatch{got: "none", want: "an Event"}
		}
		return nil
	})
	awaitPolicies(t, s.c, s.gwNS, own, merged)
	assert.Equal(t, "DENY", nested(t, policy(t, s.c, s.gwNS, merged), "spec", "action"), "the object that is not ours is left as it is")
	assert.NotNil(t, policy(t, s.c, s.gwNS, own), "the route keeps its own policy")
	st := awaitGenerateStatus(t, s.c, s.generate.Name, "the conflict", func(st ipamv1alpha1.AllowListGenerateStatus) bool {
		return hasCondition(st.Conditions, ipamv1alpha1.ConditionConflict, "True")
	})
	assert.Contains(t, generatedNames(st), merged)

	// The object that is in the way goes: the group is generated, and the own policy goes after it.
	require.NoError(t, s.c.Delete(context.Background(), foreign))
	eventually(t, "the merged policy replaces the own one", func() error {
		p := policy(t, s.c, s.gwNS, merged)
		if p == nil || policy(t, s.c, s.gwNS, own) != nil {
			return &mismatch{got: "own or no merged", want: "merged only"}
		}
		return nil
	})
}
