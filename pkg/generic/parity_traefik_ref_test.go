package generic_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

// P29, the ExtensionRef filter of the Traefik writer, through an AllowListPatch in Update mode
// (config/samples/parity/traefik-extension-ref.yaml) that depends on the Middleware the
// AllowListGenerate of traefik-middleware.yaml creates.

func loadNamespacedPatch(t *testing.T, file, ns string) *ipamv1alpha1.AllowListPatch {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "samples", "parity", file))
	require.NoError(t, err)
	p := &ipamv1alpha1.AllowListPatch{}
	require.NoError(t, yaml.UnmarshalStrict(raw, p), file)
	p.Namespace = ns
	p.Spec.TargetRef.Selector = &metav1.LabelSelector{MatchLabels: scopeLabels(ns)}
	return p
}

// interposer lets a test act right before a request of the controller reaches the API server.
type interposer struct {
	next  http.RoundTripper
	armed atomic.Bool
	match func(*http.Request) bool
	act   func()
}

func (i *interposer) RoundTrip(req *http.Request) (*http.Response, error) {
	if i.match(req) && i.armed.CompareAndSwap(true, false) {
		i.act()
	}
	return i.next.RoundTrip(req)
}

// refOptions: the Middleware that is not there yet is waited for 100 ms, and what is looked up is
// read again after 300 ms.
var refOptions = generic.Options{LookupTTL: 300 * time.Millisecond, LookupMissingRetry: 100 * time.Millisecond}

// refEnv is a route of two rules (the second with a filter of its own), the CIDRs it names and the
// running controller.
type refEnv struct {
	c     client.Client
	ns    string
	run   *running
	start []any // spec.rules of the route as the test wrote it
	hook  *interposer
}

func startRef(t *testing.T, opts generic.Options) *refEnv {
	t.Helper()
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, "ref")
	setCIDRs(t, c, ns, "office", "192.168.0.0/16", "10.0.0.0/8")
	own := prefixRule("/b")
	own["filters"] = []any{map[string]any{"type": "RequestHeaderModifier", "requestHeaderModifier": map[string]any{
		"add": []any{map[string]any{"name": "x-team", "value": "web"}}}}}
	newRoute(t, c, ns, "web", ns, map[string]string{groupAnnotation: "office"}, nil, []any{parentRef("", "gw")}, prefixRule("/a"), own)
	e := &refEnv{c: c, ns: ns, start: rulesOf(t, getRoute(t, c, ns))}
	e.hook = &interposer{match: func(r *http.Request) bool { return r.Method == http.MethodPut && r.URL.Path == routePath(ns, "web") }}
	base := rest.CopyConfig(sharedAPI(t))
	base.Wrap(func(next http.RoundTripper) http.RoundTripper { e.hook.next = next; return e.hook })
	e.run = startControllerWith(t, base, opts)
	return e
}

func rulesOf(t *testing.T, route *unstructured.Unstructured) []any {
	t.Helper()
	rules, _, err := unstructured.NestedSlice(route.Object, "spec", "rules")
	require.NoError(t, err)
	return rules
}

// hasExtensionRef reports whether a rule has the filter to the Middleware named name.
func hasExtensionRef(rule any, name string) bool {
	filters, _, _ := unstructured.NestedSlice(rule.(map[string]any), "filters")
	for _, f := range filters {
		m := f.(map[string]any)
		ref, _, _ := unstructured.NestedStringMap(m, "extensionRef")
		if m["type"] == "ExtensionRef" && ref["group"] == "traefik.io" && ref["kind"] == "Middleware" && ref["name"] == name {
			return true
		}
	}
	return false
}

func awaitFilters(t *testing.T, c client.Client, ns string, want bool) {
	t.Helper()
	eventually(t, "the ExtensionRef filter of every rule", func() error {
		for i, rule := range rulesOf(t, getRoute(t, c, ns)) {
			if hasExtensionRef(rule, "web") != want {
				return &mismatch{got: "rule " + string(rune('0'+i)) + " differs", want: "the filter on every rule"}
			}
		}
		return nil
	})
}

func awaitRulesAreAtStart(t *testing.T, e *refEnv) {
	t.Helper()
	eventually(t, "the rules are as they were", func() error {
		got := rulesOf(t, getRoute(t, e.c, e.ns))
		if !assert.ObjectsAreEqual(e.start, got) {
			return &mismatch{got: fmt.Sprint(got), want: fmt.Sprint(e.start)}
		}
		return nil
	})
}

// both creates the Generate of the Middleware and the Patch of the filter.
func (e *refEnv) both(t *testing.T) (*ipamv1alpha1.AllowListGenerate, *ipamv1alpha1.AllowListPatch) {
	t.Helper()
	g, p := loadNamespacedGenerate(t, "traefik-middleware.yaml", e.ns), loadNamespacedPatch(t, "traefik-extension-ref.yaml", e.ns)
	require.NoError(t, e.c.Create(context.Background(), g))
	require.NoError(t, e.c.Create(context.Background(), p))
	t.Cleanup(func() {
		_ = e.c.Delete(context.Background(), g)
		_ = e.c.Delete(context.Background(), p)
	})
	return g, p
}

// TestParityTraefikExtensionRef is P29 (writers/traefik_l7_test.go): every rule of the route gets
// the ExtensionRef filter to the Middleware once it exists, the filters of the route stay, and the
// Patch records the route.
func TestParityTraefikExtensionRef(t *testing.T) {
	e := startRef(t, refOptions)

	_, p := e.both(t)

	awaitMiddleware(t, e.c, e.ns, "web")
	awaitFilters(t, e.c, e.ns, true)
	rules := rulesOf(t, getRoute(t, e.c, e.ns))
	require.Len(t, rules, 2, "the rule count is kept")
	filters, _, _ := unstructured.NestedSlice(rules[1].(map[string]any), "filters")
	require.Len(t, filters, 2)
	assert.Equal(t, "RequestHeaderModifier", filters[0].(map[string]any)["type"], "the route's own filter stays, first")
	assert.Equal(t, e.start[0].(map[string]any)["matches"], rules[0].(map[string]any)["matches"], "nothing else of a rule changes")
	entries := awaitPatchedEntries(t, e.c, p, "one Applied", func(en []ipamv1alpha1.PatchedObject) bool {
		return len(en) == 1 && en[0].State == ipamv1alpha1.TrackedObjectApplied
	})
	assert.Equal(t, "HTTPRoute", entries[0].Kind)
	assert.Equal(t, "web", entries[0].Name)
	assert.NotEmpty(t, entries[0].Hash)
}

// The filter is not put on the route before the Middleware exists.
func TestTraefikExtensionRefWaitsForTheMiddleware(t *testing.T) {
	e := startRef(t, generic.Options{LookupTTL: time.Hour, LookupMissingRetry: 100 * time.Millisecond})
	p := loadNamespacedPatch(t, "traefik-extension-ref.yaml", e.ns)
	create(t, e.c, p)
	mark := e.run.reqs.mark()
	awaitRead(t, e.run.reqs, mark, routePath(e.ns, "web"))
	for _, w := range e.run.reqs.writesSince(mark) {
		assert.NotContains(t, w, "httproutes", "no filter to a Middleware that is not there")
	}
	assert.Equal(t, e.start, rulesOf(t, getRoute(t, e.c, e.ns)))

	g := loadNamespacedGenerate(t, "traefik-middleware.yaml", e.ns)
	create(t, e.c, g)

	awaitMiddleware(t, e.c, e.ns, "web")
	awaitFilters(t, e.c, e.ns, true) // the resync is an hour away: the retry of a missing object brings it
}

// Deleting the Patch takes the filters back and keeps the Middleware: the route is as it started.
func TestTraefikDeletingThePatchReturnsTheRoute(t *testing.T) {
	e := startRef(t, refOptions)
	_, p := e.both(t)
	awaitFilters(t, e.c, e.ns, true)

	require.NoError(t, e.c.Delete(context.Background(), p))

	awaitRulesAreAtStart(t, e)
	assert.NotNil(t, middleware(t, e.c, e.ns, "web"), "the filter went first, the Middleware stays until its Generate goes")
}

// Deleting the Generate deletes the Middleware, and the Patch, which depends on it, takes the filters
// back at its next look: the route is as it started.
func TestTraefikDeletingTheGenerateReturnsTheRoute(t *testing.T) {
	e := startRef(t, refOptions)
	g, p := e.both(t)
	awaitFilters(t, e.c, e.ns, true)

	require.NoError(t, e.c.Delete(context.Background(), g))

	awaitNoMiddleware(t, e.c, e.ns, "web")
	awaitRulesAreAtStart(t, e)
	awaitPatchedEntries(t, e.c, p, "the entry is Reverted", func(en []ipamv1alpha1.PatchedObject) bool {
		return len(en) == 1 && en[0].State == ipamv1alpha1.TrackedObjectReverted
	})
}

// The human's test (#1328) with a route whose rules are an atomic list: delete the two objects, in
// either order, and the cluster is as it started.
func TestTraefikDeletingBothReturnsTheCluster(t *testing.T) {
	for _, first := range []string{"patch first", "generate first"} {
		t.Run(first, func(t *testing.T) {
			e := startRef(t, refOptions)
			g, p := e.both(t)
			awaitFilters(t, e.c, e.ns, true)
			objs := []client.Object{p, g}
			if first == "generate first" {
				objs = []client.Object{g, p}
			}

			for _, o := range objs {
				require.NoError(t, e.c.Delete(context.Background(), o))
			}

			awaitNoMiddleware(t, e.c, e.ns, "web")
			awaitRulesAreAtStart(t, e)
		})
	}
}

// The route changes between the controller's read and its write: the API server refuses the write
// at the old resourceVersion, and the controller renders again from the route as it is, so that the
// other change is kept.
func TestTraefikUpdateRetriesOnAConflict(t *testing.T) {
	e := startRef(t, refOptions)
	e.hook.act = func() {
		route := &unstructured.Unstructured{}
		route.SetGroupVersionKind(httpRouteGVK)
		require.NoError(t, e.c.Get(context.Background(), client.ObjectKey{Namespace: e.ns, Name: "web"}, route))
		route.SetAnnotations(map[string]string{groupAnnotation: "office", "meanwhile": "1"})
		require.NoError(t, e.c.Update(context.Background(), route))
	}
	e.hook.armed.Store(true)
	mark := e.run.reqs.mark()

	e.both(t)

	awaitFilters(t, e.c, e.ns, true)
	assert.Equal(t, "1", getRoute(t, e.c, e.ns).GetAnnotations()["meanwhile"], "the change made meanwhile is not written over")
	puts := 0
	for _, w := range e.run.reqs.writesSince(mark) {
		if w == "PUT "+routePath(e.ns, "web") {
			puts++
		}
	}
	assert.Equal(t, 2, puts, "the refused write, then the one that went through")
}

// A route that starts to be deleted between the read and the write is not written, as a target being
// deleted is not by mode Apply: the write is refused (the route changed), the route is read again,
// and the controller leaves it.
func TestTraefikUpdateDoesNotWriteATargetBeingDeleted(t *testing.T) {
	e := startRef(t, refOptions)
	e.hook.act = func() {
		route := getRoute(t, e.c, e.ns)
		route.SetFinalizers([]string{"test/hold"})
		require.NoError(t, e.c.Update(context.Background(), route))
		require.NoError(t, e.c.Delete(context.Background(), route))
	}
	e.hook.armed.Store(true)
	mark := e.run.reqs.mark()
	t.Cleanup(func() {
		updateObject(t, e.c, getRoute(t, e.c, e.ns), func(r *unstructured.Unstructured) { r.SetFinalizers(nil) })
	})

	e.both(t)

	eventually(t, "the route is being deleted", func() error {
		if getRoute(t, e.c, e.ns).GetDeletionTimestamp() == nil {
			return &mismatch{got: "a route", want: "one being deleted"}
		}
		return nil
	})
	time.Sleep(time.Second) // the controller reads it again and leaves it
	puts := 0
	for _, w := range e.run.reqs.writesSince(mark) {
		if w == "PUT "+routePath(e.ns, "web") {
			puts++
		}
	}
	assert.Equal(t, 1, puts, "the write that was refused, and none after")
	assert.Equal(t, e.start, rulesOf(t, getRoute(t, e.c, e.ns)), "no filter on a route that is going")
}

// The revert does not write a route that started to be deleted either.
func TestTraefikRevertDoesNotWriteATargetBeingDeleted(t *testing.T) {
	e := startRef(t, refOptions)
	_, p := e.both(t)
	awaitFilters(t, e.c, e.ns, true)
	e.hook.act = func() {
		route := getRoute(t, e.c, e.ns)
		route.SetFinalizers([]string{"test/hold"})
		require.NoError(t, e.c.Update(context.Background(), route))
		require.NoError(t, e.c.Delete(context.Background(), route))
	}
	t.Cleanup(func() {
		updateObject(t, e.c, getRoute(t, e.c, e.ns), func(r *unstructured.Unstructured) { r.SetFinalizers(nil) })
	})
	mark := e.run.reqs.mark()
	e.hook.armed.Store(true)

	require.NoError(t, e.c.Delete(context.Background(), p))

	eventually(t, "the route is being deleted", func() error {
		if getRoute(t, e.c, e.ns).GetDeletionTimestamp() == nil {
			return &mismatch{got: "a route", want: "one being deleted"}
		}
		return nil
	})
	time.Sleep(time.Second)
	puts := 0
	for _, w := range e.run.reqs.writesSince(mark) {
		if w == "PUT "+routePath(e.ns, "web") {
			puts++
		}
	}
	assert.Equal(t, 1, puts, "the write that was refused, and none after")
	for _, rule := range rulesOf(t, getRoute(t, e.c, e.ns)) {
		assert.True(t, hasExtensionRef(rule, "web"), "the route that is going is left as it is")
	}
}

// A null in what an Update sets removes a key, and a target that no longer has the key holds the
// patch: it is not written again, whatever wakes the controller up.
func TestTraefikUpdateWithANullWritesOnce(t *testing.T) {
	e := startRef(t, refOptions)
	updateObject(t, e.c, getRoute(t, e.c, e.ns), func(r *unstructured.Unstructured) {
		r.SetAnnotations(map[string]string{groupAnnotation: "office", "legacy": "1"})
	})
	p := &ipamv1alpha1.AllowListPatch{ObjectMeta: metav1.ObjectMeta{Namespace: e.ns, Name: "drop-legacy"}}
	p.Spec.TargetRef = ipamv1alpha1.TargetRef{
		APIVersion: "gateway.networking.k8s.io/v1", Kind: "HTTPRoute",
		Selector: &metav1.LabelSelector{MatchLabels: scopeLabels(e.ns)},
	}
	p.Spec.Mode = ipamv1alpha1.PatchModeUpdate
	p.Spec.Patch.Raw = []byte(`{"metadata":{"annotations":{"legacy":null}}}`)

	create(t, e.c, p)

	eventually(t, "the annotation is removed", func() error {
		if _, has := getRoute(t, e.c, e.ns).GetAnnotations()["legacy"]; has {
			return &mismatch{got: "legacy", want: "no legacy"}
		}
		return nil
	})
	assert.Equal(t, "office", getRoute(t, e.c, e.ns).GetAnnotations()[groupAnnotation], "the other annotations stay")
	time.Sleep(time.Second)
	mark := e.run.reqs.mark()

	setCIDRs(t, e.c, e.ns, "office", "10.0.0.0/8", "192.168.0.0/16", "10.0.0.0/8")
	updateObject(t, e.c, getRoute(t, e.c, e.ns), func(r *unstructured.Unstructured) {
		r.SetAnnotations(map[string]string{groupAnnotation: "office", "other": "1"})
	})
	awaitRead(t, e.run.reqs, mark, routePath(e.ns, "web"))
	time.Sleep(time.Second)

	for _, w := range e.run.reqs.writesSince(mark) {
		assert.NotContains(t, w, "httproutes", "the key is gone: nothing to write")
	}
}

// A route deleted between the read and the write is no error: there is nothing to patch, and the
// entry is forgotten.
func TestTraefikRouteGoneBeforeTheUpdate(t *testing.T) {
	e := startRef(t, refOptions)
	e.hook.act = func() {
		require.NoError(t, e.c.Delete(context.Background(), getRoute(t, e.c, e.ns)))
	}
	e.hook.armed.Store(true)

	_, p := e.both(t)

	eventually(t, "the route is gone", func() error {
		r := &unstructured.Unstructured{}
		r.SetGroupVersionKind(httpRouteGVK)
		if err := e.c.Get(context.Background(), client.ObjectKey{Namespace: e.ns, Name: "web"}, r); err == nil {
			return &mismatch{got: "a route", want: "none"}
		}
		return nil
	})
	st := awaitPatchedEntries(t, e.c, p, "nothing is tracked", func(en []ipamv1alpha1.PatchedObject) bool { return len(en) == 0 })
	assert.Empty(t, st)
	cur := &ipamv1alpha1.AllowListPatch{}
	require.NoError(t, e.c.Get(context.Background(), client.ObjectKeyFromObject(p), cur))
	assert.False(t, hasCondition(cur.Status.Conditions, ipamv1alpha1.ConditionInvalid, metav1.ConditionTrue), "a gone route is not invalid")
}

// `when` that turns false takes the filters back (what an Update wrote is not owned, so nothing else
// would), and true again puts them back.
func TestTraefikWhenFalseRevertsAnUpdate(t *testing.T) {
	e := startRef(t, refOptions)
	g, p := loadNamespacedGenerate(t, "traefik-middleware.yaml", e.ns), loadNamespacedPatch(t, "traefik-extension-ref.yaml", e.ns)
	p.Spec.When = `.self.metadata.?annotations.orValue({})[?"paused"].orValue("") != "1"`
	create(t, e.c, g)
	create(t, e.c, p)
	awaitFilters(t, e.c, e.ns, true)
	route := getRoute(t, e.c, e.ns)

	updateObject(t, e.c, route, func(r *unstructured.Unstructured) {
		r.SetAnnotations(map[string]string{groupAnnotation: "office", "paused": "1"})
	})

	awaitFilters(t, e.c, e.ns, false)
	awaitRulesAreAtStart(t, e)
	updateObject(t, e.c, route, func(r *unstructured.Unstructured) { r.SetAnnotations(map[string]string{groupAnnotation: "office"}) })
	awaitFilters(t, e.c, e.ns, true)
}

// The same CIDRs in another order write nothing: not the route, not the Middleware.
func TestTraefikExtensionRefIsIdempotent(t *testing.T) {
	e := startRef(t, refOptions)
	g, p := e.both(t)
	awaitFilters(t, e.c, e.ns, true)
	awaitNamespacedStatus(t, e.c, g, "settled", func(s ipamv1alpha1.AllowListGenerateStatus) bool { return len(s.Generated) == 1 })
	awaitPatchedEntries(t, e.c, p, "settled", func(en []ipamv1alpha1.PatchedObject) bool { return len(en) == 1 })
	time.Sleep(time.Second) // what the first writes caused is done
	mark := e.run.reqs.mark()

	setCIDRs(t, e.c, e.ns, "office", "10.0.0.0/8", "192.168.0.0/16", "10.0.0.0/8")
	awaitRead(t, e.run.reqs, mark, routePath(e.ns, "web"))
	time.Sleep(time.Second) // the resync of what is looked up falls within this

	assert.Empty(t, e.run.reqs.writesSince(mark), "same set, other order, and a resync: no write")
}
