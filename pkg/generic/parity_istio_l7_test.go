package generic_test

import (
	"context"
	"fmt"
	"hash/fnv"
	"strings"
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
	"github.com/runetes/ingress-allowlisting-controller/pkg/util"
)

// The Istio L7 writer's scenarios (P18-P24) through the generate controller, from the sample
// config/samples/parity/istio-l7-policy.yaml.

const annotationPrefix = "ipam.runetes.dev"

// sameNamespaceName is the name the writers give the policy of a rule of a route in the namespace of
// the Gateway, written out from the rule of writers/policy_names.go: {gw}-{route}, and
// -{fnv32a of the sorted, de-duplicated paths joined with \0} when the rule has paths.
func sameNamespaceName(gw, route string, paths ...string) string {
	if len(paths) == 0 {
		return gw + "-" + route
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(strings.Join(util.DedupSorted(paths), "\x00")))
	return fmt.Sprintf("%s-%s-%08x", gw, route, h.Sum32())
}

// l7 is a Gateway of Istio's class with the generate object of the L7 sample, running.
type l7 struct {
	c        client.Client
	gwNS     string
	gw       *unstructured.Unstructured
	scope    string
	generate *ipamv1alpha1.ClusterAllowListGenerate
	run      *running
}

// startL7 creates the CIDRs object "office", the class, a Gateway "edge" in a namespace of its own
// whose listener accepts routes of every namespace for hostnames (any when empty), and starts the
// controller with the sample. The routes are created by the test, before or after.
func startL7(t *testing.T, prefix string, listeners ...any) *l7 {
	t.Helper()
	installKinds(t)
	c := apiClient(t)
	gwNS := newTestNamespace(t, c, prefix)
	setCIDRs(t, c, gwNS, "office", "192.168.0.0/16", "10.0.0.0/8")
	class := newGatewayClass(t, c, prefix+"-class", istioClass)
	gw := newGateway(t, c, gwNS, "edge", gwNS, class, nil, listeners...)
	return &l7{c: c, gwNS: gwNS, gw: gw, scope: gwNS}
}

func (s *l7) start(t *testing.T) {
	t.Helper()
	s.run = startController(t, generic.Options{})
	s.generate = loadGenerate(t, "istio-l7-policy.yaml", s.scope)
	create(t, s.c, s.generate)
}

// route creates an HTTPRoute naming the group "office", in namespace ns, attached to the Gateway.
// The CIDRs object of the route's namespace is created when it is not the Gateway's.
func (s *l7) route(t *testing.T, ns, name string, extra map[string]string, hostnames []any, rules ...any) *unstructured.Unstructured {
	t.Helper()
	if ns != s.gwNS {
		setCIDRs(t, s.c, ns, "office", "192.168.0.0/16", "10.0.0.0/8")
	}
	annotations := map[string]string{groupAnnotation: "office"}
	for k, v := range extra {
		annotations[k] = v
	}
	return newRoute(t, s.c, ns, name, s.scope, annotations, hostnames, []any{parentRef(s.gwNS, "edge")}, rules...)
}

var appHost = []any{"app.example.com"}

// TestParityL7PerRule is P18 (writers/istio_l7_test.go): one policy per route rule, with the paths
// translated (PathPrefix /a gives /a and /a/*, Exact /b stays). A regular expression has no Istio
// equivalent: a rule with only that gets no policy, where the writer wrote one without paths, which
// allowed the CIDRs on every path of the hosts (a deliberate difference, documented).
func TestParityL7PerRule(t *testing.T) {
	s := startL7(t, "p18")
	exact := map[string]any{"matches": []any{map[string]any{"path": map[string]any{"type": "Exact", "value": "/b"}}}}
	regex := map[string]any{"matches": []any{map[string]any{"path": map[string]any{"type": "RegularExpression", "value": "/c.*"}}}}
	s.route(t, s.gwNS, "web", nil, appHost, prefixRule("/a"), exact, regex)
	s.start(t)

	byPrefix := awaitPolicy(t, s.c, s.gwNS, sameNamespaceName("edge", "web", "/a", "/a/*"))
	byExact := awaitPolicy(t, s.c, s.gwNS, sameNamespaceName("edge", "web", "/b"))

	assert.Equal(t, []any{"/a", "/a/*"}, operationOf(t, byPrefix)["paths"])
	assert.Equal(t, []any{"/b"}, operationOf(t, byExact)["paths"])
	for _, p := range []*unstructured.Unstructured{byPrefix, byExact} {
		assert.Equal(t, []any{"app.example.com"}, operationOf(t, p)["hosts"])
		assert.Equal(t, []any{"10.0.0.0/8", "192.168.0.0/16"}, remoteIPBlocks(t, p))
	}
	awaitLookedAt(t, s.run, "/apis/gateway.networking.k8s.io/v1/namespaces/"+s.gwNS+"/httproutes/web")
	awaitPolicies(t, s.c, s.gwNS, byPrefix.GetName(), byExact.GetName()) // none for the regular expression: no policy without paths
}

// awaitLookedAt waits until the controller read path at least once, and had time to act.
func awaitLookedAt(t *testing.T, run *running, path string) { awaitRead(t, run.reqs, 0, path) }

// TestParityL7GranularityHost is P19 (httproute_controller_test.go): with granularity=host there
// is one policy per route, on its hosts, without paths.
func TestParityL7GranularityHost(t *testing.T) {
	s := startL7(t, "p19")
	s.route(t, s.gwNS, "web", map[string]string{annotationPrefix + "/granularity": "host"}, appHost, prefixRule("/a"), prefixRule("/b"))
	s.start(t)

	p := awaitPolicy(t, s.c, s.gwNS, "edge-web")

	assert.Equal(t, []any{"app.example.com"}, operationOf(t, p)["hosts"])
	assert.Empty(t, operationOf(t, p)["paths"])
	awaitPolicies(t, s.c, s.gwNS, "edge-web")
}

// TestParityL7Hostnames is P20 (httproute_hostnames_test.go, httproute_controller_test.go): the hosts
// are the route's hostnames the listeners match, a route the listener does not accept (namespace
// selector) or without hostnames gets no policy.
func TestParityL7Hostnames(t *testing.T) {
	selector := map[string]any{"namespaces": map[string]any{"from": "Selector", "selector": map[string]any{"matchLabels": map[string]any{"team": "a"}}}}
	s := startL7(t, "p20", listener("http", "*.example.com", selector))
	labelled := newTestNamespace(t, s.c, "p20-a")
	require.NoError(t, s.c.Update(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: labelled, Labels: map[string]string{"team": "a"}}}))
	unlabelled := newTestNamespace(t, s.c, "p20-b")
	s.route(t, labelled, "web", nil, []any{"app.example.com", "other.test"})
	s.route(t, unlabelled, "web", nil, appHost)
	s.route(t, labelled, "silent", nil, nil)
	s.start(t)

	name := writers.CrossNamespacePolicyName(annotationPrefix, labelled, "edge", "web", nil)
	p := awaitPolicy(t, s.c, s.gwNS, name)

	assert.Equal(t, []any{"app.example.com"}, operationOf(t, p)["hosts"], "the hostnames the listener matches, not the route's other hostnames")
	awaitRead(t, s.run.reqs, 0, "/apis/gateway.networking.k8s.io/v1/namespaces/"+unlabelled+"/httproutes/web")
	awaitPolicies(t, s.c, s.gwNS, name)
}

// TestParityL7SameNamespaceName is P21 (writers/policy_names_test.go): in the namespace of the
// route the policy is {gw}-{route}[-hash of the paths] and the route owns it.
func TestParityL7SameNamespaceName(t *testing.T) {
	s := startL7(t, "p21")
	route := s.route(t, s.gwNS, "web", nil, appHost, prefixRule("/a"))
	s.start(t)

	p := awaitPolicy(t, s.c, s.gwNS, sameNamespaceName("edge", "web", "/a", "/a/*"))

	require.Len(t, p.GetOwnerReferences(), 1)
	assert.Equal(t, route.GetUID(), p.GetOwnerReferences()[0].UID, "the route owns it")
	assert.Equal(t, "HTTPRoute", p.GetOwnerReferences()[0].Kind)
	assert.Equal(t, "web", p.GetLabels()[writers.OwnerNameLabel(annotationPrefix)])
	assert.Equal(t, "HTTPRoute", p.GetLabels()[writers.OwnerKindLabel(annotationPrefix)])
}

// TestParityL7CrossNamespace is P22 (policy_names_helpers_test.go, long_merge_key_test.go): a route
// of another namespace gets its policy in the Gateway's, named {routeNS}.{gw}.{route}.{hash8}, not
// owned (an owner reference cannot cross namespaces) and found, and deleted, through its labels. The
// name never exceeds 253 characters, and its hash is kept.
func TestParityL7CrossNamespace(t *testing.T) {
	s := startL7(t, "p22")
	routeNS := newTestNamespace(t, s.c, "p22-routes")
	short := s.route(t, routeNS, "web", nil, appHost, prefixRule("/a"))
	longName := strings.Repeat("r", 240)
	s.route(t, routeNS, longName, nil, appHost)
	s.start(t)

	shortName := writers.CrossNamespacePolicyName(annotationPrefix, routeNS, "edge", "web", []string{"/a", "/a/*"})
	p := awaitPolicy(t, s.c, s.gwNS, shortName)

	assert.Empty(t, p.GetOwnerReferences(), "no owner reference across namespaces")
	assert.Equal(t, writers.LabelSafe(routeNS), p.GetLabels()[writers.OwnerNamespaceLabel(annotationPrefix)])
	long := writers.CrossNamespacePolicyName(annotationPrefix, routeNS, "edge", longName, nil)
	require.Len(t, long, 253, "the readable part is cut to the limit")
	got := awaitPolicy(t, s.c, s.gwNS, long)
	assert.Equal(t, writers.LabelSafe(longName), got.GetLabels()[writers.OwnerNameLabel(annotationPrefix)], "the label value is cut and hashed too")

	require.NoError(t, s.c.Delete(context.Background(), short))
	awaitNoPolicy(t, s.c, s.gwNS, shortName)
	assert.NotNil(t, policy(t, s.c, s.gwNS, long), "only the policy of the deleted route goes")
}

// TestParityL7StaleOutputsDeleted is P23 (httproute_controller_test.go): the policies a route no
// longer renders are deleted, when its rules change, when it moves to another Gateway, and when it
// loses its annotation.
func TestParityL7StaleOutputsDeleted(t *testing.T) {
	s := startL7(t, "p23")
	other := newGateway(t, s.c, s.gwNS, "second", s.scope, s.gw.Object["spec"].(map[string]any)["gatewayClassName"].(string), nil)
	route := s.route(t, s.gwNS, "web", nil, appHost, prefixRule("/a"), prefixRule("/b"))
	s.start(t)
	first, second := sameNamespaceName("edge", "web", "/a", "/a/*"), sameNamespaceName("edge", "web", "/b", "/b/*")
	awaitPolicies(t, s.c, s.gwNS, first, second)

	// A rule goes.
	updateObject(t, s.c, route, func(r *unstructured.Unstructured) {
		require.NoError(t, unstructured.SetNestedSlice(r.Object, []any{prefixRule("/a")}, "spec", "rules"))
	})
	awaitPolicies(t, s.c, s.gwNS, first)

	// The route moves to the other Gateway.
	updateObject(t, s.c, route, func(r *unstructured.Unstructured) {
		require.NoError(t, unstructured.SetNestedSlice(r.Object, []any{parentRef(s.gwNS, other.GetName())}, "spec", "parentRefs"))
	})
	awaitPolicies(t, s.c, s.gwNS, sameNamespaceName("second", "web", "/a", "/a/*"))

	// And loses its annotation.
	updateObject(t, s.c, route, func(r *unstructured.Unstructured) { r.SetAnnotations(nil) })
	awaitPolicies(t, s.c, s.gwNS)
}

// TestParityStartupOrphanCleanup is P24 (merged_orphan_test.go): after a restart, the policies of
// a route deleted while the controller was down, and the ones a rule that went while it was down
// rendered, are deleted; an object that is not ours is left alone.
func TestParityStartupOrphanCleanup(t *testing.T) {
	s := startL7(t, "p24")
	kept := s.route(t, s.gwNS, "kept", nil, appHost, prefixRule("/a"), prefixRule("/b"))
	gone := s.route(t, s.gwNS, "gone", nil, []any{"gone.example.com"}, prefixRule("/x"))
	s.start(t)
	keptA, keptB, goneX := sameNamespaceName("edge", "kept", "/a", "/a/*"), sameNamespaceName("edge", "kept", "/b", "/b/*"), sameNamespaceName("edge", "gone", "/x", "/x/*")
	awaitPolicies(t, s.c, s.gwNS, keptA, keptB, goneX)
	foreign := object(policyGVK, s.gwNS, "somebody-elses", map[string]string{"owner": "somebody-else"}, nil, map[string]any{"action": "DENY"})
	create(t, s.c, foreign)
	s.run.stop(t)

	// While the controller is down: a route is deleted, another loses a rule.
	require.NoError(t, s.c.Delete(context.Background(), gone))
	updateObject(t, s.c, kept, func(r *unstructured.Unstructured) {
		require.NoError(t, unstructured.SetNestedSlice(r.Object, []any{prefixRule("/a")}, "spec", "rules"))
	})
	require.Len(t, policiesOf(t, s.c, s.gwNS), 4, "precondition: nothing cleaned up while down")

	s.run = startController(t, generic.Options{})

	awaitPolicies(t, s.c, s.gwNS, keptA, foreign.GetName())
}
