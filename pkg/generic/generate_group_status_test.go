package generic_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/controllers/writers"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

// status.generated[].group of the merge sample: after create, when members go, on a conflict and
// after a restart; and the idempotence of the output, whatever the order of the CIDRs and of the
// members.

func generatedByName(st ipamv1alpha1.AllowListGenerateStatus) map[string]ipamv1alpha1.GeneratedObject {
	out := map[string]ipamv1alpha1.GeneratedObject{}
	for _, g := range st.Generated {
		out[g.Name] = g
	}
	return out
}

func TestGroupedStatusRecordsTheGroupOfEachObject(t *testing.T) {
	s := startMerge(t, "gg1")
	ns := newTestNamespace(t, s.c, "gg1-a")
	cidrs := []string{"1.2.3.4/32"}
	first := s.member(t, ns, "first", "shared", cidrs, []any{"first.example.com"}, nil)
	second := s.member(t, ns, "second", "shared", cidrs, []any{"second.example.com"}, nil)
	s.member(t, ns, "solo", "", cidrs, []any{"solo.example.com"}, nil)
	merged := mergedName("edge", "shared")
	solo := writers.CrossNamespacePolicyName(annotationPrefix, ns, "edge", "solo", nil)

	// After create.
	st := awaitGenerateStatus(t, s.c, s.generate.Name, "two objects", func(st ipamv1alpha1.AllowListGenerateStatus) bool {
		return len(st.Generated) == 2 && st.Generated[0].Hash != "" && st.Generated[1].Hash != "" && st.MatchedTargets == 3
	})
	by := generatedByName(st)
	require.Contains(t, by, merged)
	require.Contains(t, by, solo)
	assert.Equal(t, "merge/"+s.gwNS+"/edge/shared", by[merged].Group, "the group is the key groupBy gave")
	assert.Empty(t, by[merged].Source, "a group has no single target")
	assert.Equal(t, ipamv1alpha1.TrackedObjectApplied, by[merged].State)
	assert.Equal(t, s.gwNS, by[merged].Namespace)
	assert.Equal(t, "route/"+s.gwNS+"/edge/"+ns+"/solo", by[solo].Group, "a route without a merge key is a group of its own per Gateway")
	assert.EqualValues(t, 2, st.Outputs)
	p := policy(t, s.c, s.gwNS, merged)
	assert.Equal(t, string(p.GetUID()), by[merged].UID)

	// The members go: the entry of their group goes with them, the other stays.
	require.NoError(t, s.c.Delete(context.Background(), first))
	awaitGenerateStatus(t, s.c, s.generate.Name, "still the group", func(st ipamv1alpha1.AllowListGenerateStatus) bool {
		return len(st.Generated) == 2 && st.MatchedTargets == 2
	})
	require.NoError(t, s.c.Delete(context.Background(), second))
	st = awaitGenerateStatus(t, s.c, s.generate.Name, "only the route alone", func(st ipamv1alpha1.AllowListGenerateStatus) bool {
		return len(st.Generated) == 1 && st.MatchedTargets == 1
	})
	assert.Equal(t, []string{solo}, generatedNames(st))
}

func TestGroupedStatusRecordsAConflictWithItsGroup(t *testing.T) {
	s := startMerge(t, "gg2")
	ns := newTestNamespace(t, s.c, "gg2-a")
	taken := mergedName("edge", "taken")
	create(t, s.c, object(policyGVK, s.gwNS, taken, nil, nil, map[string]any{"action": "DENY"}))

	s.member(t, ns, "web", "taken", []string{"1.2.3.4/32"}, []any{"web.example.com"}, nil)

	st := awaitGenerateStatus(t, s.c, s.generate.Name, "the conflict", func(st ipamv1alpha1.AllowListGenerateStatus) bool {
		return len(st.Generated) == 1 && st.Generated[0].State == ipamv1alpha1.TrackedObjectConflict
	})
	assert.Equal(t, "merge/"+s.gwNS+"/edge/taken", st.Generated[0].Group)
	assert.Equal(t, taken, st.Generated[0].Name)
	assert.Empty(t, st.Generated[0].Hash, "nothing was written")
	assert.True(t, hasCondition(st.Conditions, ipamv1alpha1.ConditionConflict, metav1.ConditionTrue))
	assert.EqualValues(t, 0, st.Outputs)
	assert.Equal(t, "DENY", nested(t, policy(t, s.c, s.gwNS, taken), "spec", "action"), "the object that is not ours is left as it is")
}

func TestGroupedStatusAfterControllerRestart(t *testing.T) {
	s := startMerge(t, "gg3")
	ns := newTestNamespace(t, s.c, "gg3-a")
	cidrs := []string{"1.2.3.4/32"}
	s.member(t, ns, "first", "shared", cidrs, []any{"first.example.com"}, nil)
	s.member(t, ns, "second", "shared", cidrs, []any{"second.example.com"}, nil)
	s.member(t, ns, "solo", "", cidrs, []any{"solo.example.com"}, nil)
	before := awaitGenerateStatus(t, s.c, s.generate.Name, "two objects", func(st ipamv1alpha1.AllowListGenerateStatus) bool {
		return len(st.Generated) == 2 && st.Generated[0].Hash != "" && st.Generated[1].Hash != "" && st.MatchedTargets == 3
	})
	version := generateVersion(t, s.c, s.generate.Name)
	s.run.stop(t)

	run := startController(t, generic.Options{})
	mark := run.reqs.mark()
	awaitRead(t, run.reqs, mark, "/apis/gateway.networking.k8s.io/v1/namespaces/"+ns+"/httproutes/solo")

	assert.Empty(t, writesTo(run.reqs.writesSince(mark), "authorizationpolicies", "allowlistgenerates"), "what was recorded is in place: nothing is written")
	assert.Equal(t, version, generateVersion(t, s.c, s.generate.Name), "the status is not written again")
	assert.Equal(t, before.Generated, generateStatus(t, s.c, s.generate.Name).Generated, "the groups are the same")

	// The restarted controller removes exactly what was recorded when the object goes.
	require.NoError(t, s.c.Delete(context.Background(), s.generate))
	awaitPolicies(t, s.c, s.gwNS)
}

// The object of a group is put back when someone deletes it or edits it, through any of its members.
func TestMergeGroupDriftIsRepaired(t *testing.T) {
	s := startMerge(t, "gg5")
	ns := newTestNamespace(t, s.c, "gg5-a")
	s.member(t, ns, "web", "shared", []string{"1.2.3.4/32"}, []any{"web.example.com"}, nil)
	name := mergedName("edge", "shared")
	awaitPolicy(t, s.c, s.gwNS, name)
	awaitGenerateStatus(t, s.c, s.generate.Name, "recorded", func(st ipamv1alpha1.AllowListGenerateStatus) bool {
		return len(st.Generated) == 1 && st.Generated[0].Hash != ""
	})

	require.NoError(t, s.c.Delete(context.Background(), policy(t, s.c, s.gwNS, name)))
	awaitPolicy(t, s.c, s.gwNS, name)

	updateObject(t, s.c, object(policyGVK, s.gwNS, name, nil, nil, nil), func(p *unstructured.Unstructured) {
		require.NoError(t, unstructured.SetNestedSlice(p.Object, []any{}, "spec", "rules"))
	})
	eventually(t, "the rules are back", func() error {
		if got := rulesOfPolicy(t, policy(t, s.c, s.gwNS, name)); len(got) != 1 {
			return &mismatch{got: "no rules", want: "one rule"}
		}
		return nil
	})
}

// The same logical input renders the same bytes: the CIDRs of a group in another order, in another
// group annotation order, the hostnames and the rules of a member in another order, write nothing:
// no apply, no status update, no Event, and the hash of the entry does not change.
func TestMergeGroupShuffledInputWritesNothing(t *testing.T) {
	s := startMerge(t, "gg4")
	nsA, nsB := newTestNamespace(t, s.c, "gg4-a"), newTestNamespace(t, s.c, "gg4-b")
	pair := []string{"10.0.0.0/8", "192.168.0.0/16"}
	shared := "shared"
	web := s.member(t, nsA, "web", shared, pair, []any{"b.example.com", "a.example.com"}, nil, prefixRule("/x", "/y"), prefixRule("/z"))
	s.member(t, nsB, "api", shared, []string{"192.168.0.0/16", "10.0.0.0/8", "172.16.0.0/12"}, []any{"c.example.com"}, nil)
	name := mergedName("edge", shared)
	st := awaitGenerateStatus(t, s.c, s.generate.Name, "written", func(st ipamv1alpha1.AllowListGenerateStatus) bool {
		return len(st.Generated) == 1 && st.Generated[0].Hash != "" && st.MatchedTargets == 2
	})
	hash := st.Generated[0].Hash
	version := generateVersion(t, s.c, s.generate.Name)
	policyVersion := policy(t, s.c, s.gwNS, name).GetResourceVersion()
	events := len(allEvents(t, s.c, nsA)) + len(allEvents(t, s.c, nsB)) + len(allEvents(t, s.c, s.gwNS))
	mark := s.run.reqs.mark()

	// The CIDRs of both members in another order, then the web route's hostnames and rules.
	setCIDRs(t, s.c, nsA, "web", pair[1], pair[0])
	setCIDRs(t, s.c, nsB, "api", "172.16.0.0/12", "10.0.0.0/8", "192.168.0.0/16")
	updateObject(t, s.c, web, func(r *unstructured.Unstructured) {
		require.NoError(t, unstructured.SetNestedSlice(r.Object, []any{"a.example.com", "b.example.com"}, "spec", "hostnames"))
		require.NoError(t, unstructured.SetNestedSlice(r.Object, []any{prefixRule("/z"), prefixRule("/y", "/x")}, "spec", "rules"))
	})
	awaitRead(t, s.run.reqs, mark, "/apis/gateway.networking.k8s.io/v1/namespaces/"+nsA+"/httproutes/web")
	awaitRead(t, s.run.reqs, mark, "/apis/gateway.networking.k8s.io/v1/namespaces/"+nsB+"/httproutes/api")

	assert.Empty(t, writesTo(s.run.reqs.writesSince(mark), "authorizationpolicies", "allowlistgenerates"), "nothing is applied, and the status is not written")
	assert.Equal(t, hash, generateStatus(t, s.c, s.generate.Name).Generated[0].Hash)
	assert.Equal(t, version, generateVersion(t, s.c, s.generate.Name))
	assert.Equal(t, policyVersion, policy(t, s.c, s.gwNS, name).GetResourceVersion())
	assert.Equal(t, events, len(allEvents(t, s.c, nsA))+len(allEvents(t, s.c, nsB))+len(allEvents(t, s.c, s.gwNS)), "no new Event")
}
