package generic_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

// status.generated[] records what a generate object created: after create, when targets come and
// go, after a conflict (see TestParityConflictNotAdopted) and after a restart.

func TestGeneratedStatusAfterCreate(t *testing.T) {
	s := startL4(t, "gs1", istioClass, true)
	p := awaitPolicy(t, s.c, s.ns, "edge")

	st := awaitGenerateStatus(t, s.c, s.generate.Name, "edge is generated", func(st ipamv1alpha1.AllowListGenerateStatus) bool {
		return len(st.Generated) == 1 && st.Generated[0].Hash != ""
	})

	g := st.Generated[0]
	assert.Equal(t, "security.istio.io/v1", g.APIVersion)
	assert.Equal(t, "AuthorizationPolicy", g.Kind)
	assert.Equal(t, s.ns, g.Namespace)
	assert.Equal(t, "edge", g.Name)
	assert.Equal(t, string(p.GetUID()), g.UID)
	assert.Equal(t, "Gateway/"+s.ns+"/edge", g.Source, "the target it was generated for")
	assert.Equal(t, ipamv1alpha1.TrackedObjectApplied, g.State)
	assert.NotNil(t, g.LastApplied)
	assert.NotEmpty(t, g.ResourceVersion)
	assert.EqualValues(t, 1, st.MatchedTargets)
	assert.EqualValues(t, 1, st.Outputs)
	assert.True(t, hasCondition(st.Conditions, ipamv1alpha1.ConditionReady, metav1.ConditionTrue))
}

func TestGeneratedStatusTracksTargetsAddedAndRemoved(t *testing.T) {
	s := startL4(t, "gs2", istioClass, true)
	awaitGenerateStatus(t, s.c, s.generate.Name, "edge", func(st ipamv1alpha1.AllowListGenerateStatus) bool { return len(st.Generated) == 1 })

	second := newGateway(t, s.c, s.ns, "second", s.ns, s.class, map[string]string{groupAnnotation: "office"})
	st := awaitGenerateStatus(t, s.c, s.generate.Name, "two are generated", func(st ipamv1alpha1.AllowListGenerateStatus) bool { return len(st.Generated) == 2 })
	assert.Equal(t, []string{"edge", "second"}, generatedNames(st), "in identity order")
	assert.EqualValues(t, 2, st.MatchedTargets)

	require.NoError(t, s.c.Delete(context.Background(), second))
	st = awaitGenerateStatus(t, s.c, s.generate.Name, "one is left", func(st ipamv1alpha1.AllowListGenerateStatus) bool { return len(st.Generated) == 1 })
	assert.Equal(t, []string{"edge"}, generatedNames(st))
	assert.EqualValues(t, 1, st.MatchedTargets)
	awaitNoPolicy(t, s.c, s.ns, "second")
}

func TestGeneratedStatusAfterControllerRestart(t *testing.T) {
	s := startL4(t, "gs3", istioClass, true)
	before := awaitGenerateStatus(t, s.c, s.generate.Name, "edge", func(st ipamv1alpha1.AllowListGenerateStatus) bool { return len(st.Generated) == 1 })
	version := generateVersion(t, s.c, s.generate.Name)
	s.run.stop(t)

	run := startController(t, generic.Options{})
	mark := run.reqs.mark()
	awaitRead(t, run.reqs, mark, "/apis/gateway.networking.k8s.io/v1/namespaces/"+s.ns+"/gateways/edge")

	assert.Empty(t, writesTo(run.reqs.writesSince(mark), "authorizationpolicies", "allowlistgenerates"), "what was recorded is in place: nothing is written")
	assert.Equal(t, version, generateVersion(t, s.c, s.generate.Name), "the status is not written again")
	assert.Equal(t, before.Generated, generateStatus(t, s.c, s.generate.Name).Generated)

	// The restarted controller removes exactly what was recorded when the object goes.
	require.NoError(t, s.c.Delete(context.Background(), s.generate))
	awaitNoPolicy(t, s.c, s.ns, "edge")
}

func writesTo(writes []string, parts ...string) []string {
	var out []string
	for _, w := range writes {
		for _, p := range parts {
			if containsStr(w, p) {
				out = append(out, w)
				break
			}
		}
	}
	return out
}

func containsStr(s, sub string) bool { return strings.Contains(s, sub) }

func getConfigMapObject() *corev1.ConfigMap { return &corev1.ConfigMap{} }

func getConfigMap(t *testing.T, c client.Client, ns, name string) *corev1.ConfigMap {
	t.Helper()
	cm := getConfigMapObject()
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, cm))
	return cm
}

func generateVersion(t *testing.T, c client.Client, name string) string {
	t.Helper()
	g := &ipamv1alpha1.ClusterAllowListGenerate{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: name}, g))
	return g.ResourceVersion
}

// TestNamespacedGenerateWritesInItsNamespaceOnly covers #1326 and foreach: an AllowListGenerate acts
// on the targets of its own namespace, creates one object per item in the order of the list, owned
// by the target, and deletes the ones an item no longer renders and all of them with itself.
func TestNamespacedGenerateWritesInItsNamespaceOnly(t *testing.T) {
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, "ns1")
	other := newTestNamespace(t, c, "ns1-other")
	two := []any{listener("a", "", nil), listener("b", "", nil)}
	gw := newGateway(t, c, ns, "edge", ns, "x", nil, two...)
	newGateway(t, c, other, "edge", ns, "x", nil, two...)
	startController(t, generic.Options{})
	g := &ipamv1alpha1.AllowListGenerate{ObjectMeta: metav1.ObjectMeta{Name: "listeners", Namespace: ns}}
	g.Spec.TargetRef = ipamv1alpha1.TargetRef{APIVersion: "gateway.networking.k8s.io/v1", Kind: "Gateway", Selector: &metav1.LabelSelector{MatchLabels: scopeLabels(ns)}}
	g.Spec.Foreach = ".self.spec.listeners"
	g.Spec.Name = `.self.metadata.name + "-" + .item.name`
	g.Spec.Template.Raw = []byte(`{"apiVersion":"\"v1\"","kind":"\"ConfigMap\"","data":{"port":"string(.item.port)","index":"string(.index)"}}`)
	create(t, c, g)

	st := awaitNamespacedStatus(t, c, g, "two objects", func(st ipamv1alpha1.AllowListGenerateStatus) bool { return len(st.Generated) == 2 })

	assert.Equal(t, []string{"edge-a", "edge-b"}, generatedNames(st))
	assert.Equal(t, "Gateway/"+ns+"/edge#edge-a", st.Generated[0].Source, "the item is told apart in the source")
	cm := getConfigMap(t, c, ns, "edge-b")
	assert.Equal(t, "80", cm.Data["port"])
	assert.Equal(t, "1", cm.Data["index"])
	require.Len(t, cm.OwnerReferences, 1)
	assert.Equal(t, gw.GetUID(), cm.OwnerReferences[0].UID)
	assert.Equal(t, "Gateway", cm.Labels[generic.OwnerKindLabel(annotationPrefix)])
	assert.Equal(t, "n-"+ns+".listeners", cm.Labels[generic.GeneratorLabel(annotationPrefix)])
	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion("v1")
	list.SetKind("ConfigMapList")
	require.NoError(t, c.List(context.Background(), list, client.InNamespace(other), client.MatchingLabels{"app.kubernetes.io/managed-by": managedBy}))
	assert.Empty(t, list.Items, "nothing in the other namespace")

	updateObject(t, c, gw, func(o *unstructured.Unstructured) {
		require.NoError(t, unstructured.SetNestedSlice(o.Object, []any{listener("a", "", nil)}, "spec", "listeners"))
	})
	awaitNamespacedStatus(t, c, g, "one object", func(st ipamv1alpha1.AllowListGenerateStatus) bool { return len(st.Generated) == 1 })
	eventually(t, "edge-b is deleted", func() error {
		err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "edge-b"}, getConfigMapObject())
		if !apierrors.IsNotFound(err) {
			return &mismatch{got: "still there", want: "gone"}
		}
		return nil
	})

	require.NoError(t, c.Delete(context.Background(), g))
	eventually(t, "edge-a is deleted with the generate object", func() error {
		err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "edge-a"}, getConfigMapObject())
		if !apierrors.IsNotFound(err) {
			return &mismatch{got: "still there", want: "gone"}
		}
		return nil
	})
}

// A namespaced AllowListGenerate cannot create a cluster-scoped object: the use of a
// ClusterAllowListGenerate is reported as Invalid.
func TestNamespacedGenerateRefusesClusterScopedOutput(t *testing.T) {
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, "ns2")
	newGateway(t, c, ns, "edge", ns, "x", nil)
	startController(t, generic.Options{})
	g := &ipamv1alpha1.AllowListGenerate{ObjectMeta: metav1.ObjectMeta{Name: "classes", Namespace: ns}}
	g.Spec.TargetRef = ipamv1alpha1.TargetRef{APIVersion: "gateway.networking.k8s.io/v1", Kind: "Gateway", Selector: &metav1.LabelSelector{MatchLabels: scopeLabels(ns)}}
	g.Spec.Name = ".self.metadata.name"
	g.Spec.Template.Raw = []byte(`{"apiVersion":"\"gateway.networking.k8s.io/v1\"","kind":"\"GatewayClass\""}`)
	create(t, c, g)

	eventually(t, "the Invalid condition", func() error {
		got := &ipamv1alpha1.AllowListGenerate{}
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(g), got))
		if !hasCondition(got.Status.Conditions, ipamv1alpha1.ConditionInvalid, metav1.ConditionTrue) {
			return &mismatch{got: "no Invalid", want: "Invalid"}
		}
		assert.Contains(t, got.Status.Conditions[len(got.Status.Conditions)-1].Message+conditionMessage(got.Status.Conditions, ipamv1alpha1.ConditionInvalid), "ClusterAllowListGenerate")
		return nil
	})
}

func conditionMessage(conds []metav1.Condition, typ string) string {
	for _, c := range conds {
		if c.Type == typ {
			return c.Message
		}
	}
	return ""
}

// The CIDRs of a Gateway in another order write nothing (the generate path of the idempotence
// tests of the patch controller).

type genIdempotence struct {
	c      client.Client
	s      *l4
	hash   string
	events int
}

func startGenIdempotence(t *testing.T, prefix string, prepare func(c client.Client, ns string) string) *genIdempotence {
	t.Helper()
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, prefix)
	group := prepare(c, ns)
	class := newGatewayClass(t, c, prefix+"-class", istioClass)
	gw := newGateway(t, c, ns, "edge", ns, class, map[string]string{groupAnnotation: group})
	run := startController(t, generic.Options{})
	g := loadGenerate(t, "istio-l4-policy.yaml", ns)
	create(t, c, g)
	st := awaitGenerateStatus(t, c, g.Name, "edge is generated", func(st ipamv1alpha1.AllowListGenerateStatus) bool {
		return len(st.Generated) == 1 && st.Generated[0].State == ipamv1alpha1.TrackedObjectApplied
	})
	awaitGenerateStable(t, c, g.Name)
	return &genIdempotence{c: c, s: &l4{c: c, ns: ns, class: class, gw: gw, generate: g, run: run}, hash: st.Generated[0].Hash, events: countEvents(t, c, ns)}
}

func awaitGenerateStable(t *testing.T, c client.Client, name string) {
	t.Helper()
	last, stable := "", 0
	eventually(t, "the generate object settles", func() error {
		v := generateVersion(t, c, name)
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

func (i *genIdempotence) assertNothingWritten(t *testing.T, mark int, version string) {
	t.Helper()
	awaitRead(t, i.s.run.reqs, mark, "/apis/gateway.networking.k8s.io/v1/namespaces/"+i.s.ns+"/gateways/edge")
	assert.Empty(t, i.s.run.reqs.writesSince(mark), "no API write")
	st := generateStatus(t, i.c, i.s.generate.Name)
	assert.Equal(t, i.hash, st.Generated[0].Hash, "the same hash")
	assert.Equal(t, version, generateVersion(t, i.c, i.s.generate.Name), "the status is not written")
	assert.Equal(t, i.events, countEvents(t, i.c, i.s.ns), "no new Event")
}

func TestShuffledCIDRsOfACIDRsObjectGenerateNothing(t *testing.T) {
	i := startGenIdempotence(t, "gidem-cidrs", func(c client.Client, ns string) string {
		setCIDRs(t, c, ns, "office", someCIDRs...)
		return "office"
	})
	for round := range 3 {
		mark, version := i.s.run.reqs.mark(), generateVersion(t, i.c, i.s.generate.Name)
		order := shuffled(someCIDRs)
		if round == 0 {
			order = reversed(someCIDRs)
		}
		setCIDRs(t, i.c, i.s.ns, "office", order...)

		i.assertNothingWritten(t, mark, version)
	}
}

func TestShuffledCIDRsOfARemoteSourceGenerateNothing(t *testing.T) {
	i := startGenIdempotence(t, "gidem-remote", func(c client.Client, ns string) string {
		remote := &ipamv1alpha1.CIDRs{}
		remote.Namespace, remote.Name = ns, "feed"
		remote.Spec.Location.URI = "https://example.com/ranges.json"
		remote.Spec.Location.CEL = "data"
		create(t, c, remote)
		setCIDRs(t, c, ns, "feed", someCIDRs...)
		return "feed"
	})
	for range 3 {
		mark, version := i.s.run.reqs.mark(), generateVersion(t, i.c, i.s.generate.Name)
		setCIDRs(t, i.c, i.s.ns, "feed", shuffled(someCIDRs)...)

		i.assertNothingWritten(t, mark, version)
	}
}

func TestShuffledCIDRsAcrossTwoCIDRsObjectsGenerateNothing(t *testing.T) {
	first, second := someCIDRs[:3], someCIDRs[3:]
	i := startGenIdempotence(t, "gidem-two", func(c client.Client, ns string) string {
		setCIDRs(t, c, ns, "a", first...)
		setCIDRs(t, c, ns, "b", second...)
		return "a,b"
	})
	steps := []struct {
		name  string
		cidrs []string
	}{{"a", shuffled(someCIDRs)}, {"b", shuffled(first)}, {"a", shuffled(second)}, {"b", shuffled(someCIDRs)}}
	for _, step := range steps {
		mark, version := i.s.run.reqs.mark(), generateVersion(t, i.c, i.s.generate.Name)
		setCIDRs(t, i.c, i.s.ns, step.name, step.cidrs...)
		i.assertNothingWritten(t, mark, version)
	}

	mark, version := i.s.run.reqs.mark(), generateVersion(t, i.c, i.s.generate.Name)
	updateObject(t, i.c, i.s.gw, func(g *unstructured.Unstructured) { g.SetAnnotations(map[string]string{groupAnnotation: "b,a"}) })
	i.assertNothingWritten(t, mark, version)
	assert.Equal(t, []any{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "2001:db8::/32", "23.0.0.0/12", "fd00::/8"}, remoteIPBlocks(t, policy(t, i.c, i.s.ns, "edge")))
}
