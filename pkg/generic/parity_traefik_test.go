package generic_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/controllers/writers"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

// The Traefik writer's Middleware (P28) through an AllowListGenerate, and the pattern that replaces
// its second half: an AllowListPatch that depends on the generated object (iac 7). The ExtensionRef
// filter on spec.rules, an atomic list, is not here: see docs/allowlist-patch.md.

// loadNamespacedGenerate reads a sample of config/samples/parity into the AllowListGenerate it holds,
// in namespace ns, scoped to the targets of the test by a label selector.
func loadNamespacedGenerate(t *testing.T, file, ns string) *ipamv1alpha1.AllowListGenerate {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "samples", "parity", file))
	require.NoError(t, err)
	g := &ipamv1alpha1.AllowListGenerate{}
	require.NoError(t, yaml.UnmarshalStrict(raw, g), file)
	g.Namespace = ns
	g.Spec.TargetRef.Selector = &metav1.LabelSelector{MatchLabels: scopeLabels(ns)}
	return g
}

func middleware(t *testing.T, c client.Client, ns, name string) *unstructured.Unstructured {
	t.Helper()
	m := &unstructured.Unstructured{}
	m.SetGroupVersionKind(middlewareGVK)
	err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, m)
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(t, err)
	return m
}

func awaitMiddleware(t *testing.T, c client.Client, ns, name string) *unstructured.Unstructured {
	t.Helper()
	var m *unstructured.Unstructured
	eventually(t, fmt.Sprintf("Middleware %s/%s", ns, name), func() error {
		if m = middleware(t, c, ns, name); m == nil {
			return &mismatch{got: "no Middleware", want: "a Middleware"}
		}
		return nil
	})
	return m
}

func awaitNoMiddleware(t *testing.T, c client.Client, ns, name string) {
	t.Helper()
	eventually(t, fmt.Sprintf("Middleware %s/%s is gone", ns, name), func() error {
		if middleware(t, c, ns, name) != nil {
			return &mismatch{got: "a Middleware", want: "none"}
		}
		return nil
	})
}

func routePath(ns, name string) string {
	return "/apis/gateway.networking.k8s.io/v1/namespaces/" + ns + "/httproutes/" + name
}

// startTraefik creates a CIDRs object and a route that names it, and starts the controller.
func startTraefik(t *testing.T, opts generic.Options) (c client.Client, ns string, route *unstructured.Unstructured, run *running) {
	t.Helper()
	installKinds(t)
	c = apiClient(t)
	ns = newTestNamespace(t, c, "traefik")
	setCIDRs(t, c, ns, "office", "192.168.0.0/16", "10.0.0.0/8")
	route = newRoute(t, c, ns, "web", ns, map[string]string{groupAnnotation: "office"}, nil, []any{parentRef("", "gw")}, prefixRule("/a"))
	return c, ns, route, startController(t, opts)
}

// TestParityTraefikMiddleware is P28 (writers/traefik_l7_test.go): the Middleware is named after the
// route, in the route's namespace, owned by the route, and allows the sorted CIDRs.
func TestParityTraefikMiddleware(t *testing.T) {
	c, ns, route, _ := startTraefik(t, generic.Options{})
	g := loadNamespacedGenerate(t, "traefik-middleware.yaml", ns)

	create(t, c, g)

	m := awaitMiddleware(t, c, ns, "web")
	assert.Equal(t, []any{"10.0.0.0/8", "192.168.0.0/16"}, nested(t, m, "spec", "ipAllowList", "sourceRange"))
	owners := m.GetOwnerReferences()
	require.Len(t, owners, 1)
	assert.Equal(t, metav1.OwnerReference{
		APIVersion: "gateway.networking.k8s.io/v1", Kind: "HTTPRoute", Name: "web", UID: route.GetUID(),
		Controller: new(true), BlockOwnerDeletion: new(true),
	}, owners[0])
	st := awaitNamespacedStatus(t, c, g, "the Middleware is recorded", func(s ipamv1alpha1.AllowListGenerateStatus) bool { return len(s.Generated) == 1 })
	assert.Equal(t, []string{"web"}, generatedNames(st))
	assert.Equal(t, "Middleware", st.Generated[0].Kind)
	assert.Equal(t, ipamv1alpha1.TrackedObjectApplied, st.Generated[0].State)
}

// TestParityTraefikOwnershipLabels is P14 for the Traefik writer (writers/ownership_test.go): the
// owner kind is HTTPRoute, with the values the writer computes, plus the generator.
func TestParityTraefikOwnershipLabels(t *testing.T) {
	c, ns, _, _ := startTraefik(t, generic.Options{})
	g := loadNamespacedGenerate(t, "traefik-middleware.yaml", ns)
	create(t, c, g)

	m := awaitMiddleware(t, c, ns, "web")

	const prefix = "ipam.runetes.dev"
	assert.Equal(t, map[string]string{
		"app.kubernetes.io/managed-by":      managedBy,
		writers.OwnerKindLabel(prefix):      writers.OwnerKindHTTPRoute,
		writers.OwnerNamespaceLabel(prefix): writers.LabelSafe(ns),
		writers.OwnerNameLabel(prefix):      "web",
		generic.GeneratorLabel(prefix):      template.LabelSafe("n-" + ns + "." + g.Name),
	}, m.GetLabels())
}

// TestParityTraefikDelete is the Generate half of the human's test (#1328): deleting the object
// deletes what it generated, and nothing else changes.
func TestParityTraefikDelete(t *testing.T) {
	c, ns, route, _ := startTraefik(t, generic.Options{})
	g := loadNamespacedGenerate(t, "traefik-middleware.yaml", ns)
	require.NoError(t, c.Create(context.Background(), g))
	awaitMiddleware(t, c, ns, "web")

	require.NoError(t, c.Delete(context.Background(), g))

	awaitNoMiddleware(t, c, ns, "web")
	assert.Equal(t, route.GetAnnotations(), getRoute(t, c, ns).GetAnnotations(), "the route is as it was")
}

func getRoute(t *testing.T, c client.Client, ns string) *unstructured.Unstructured {
	t.Helper()
	r := &unstructured.Unstructured{}
	r.SetGroupVersionKind(httpRouteGVK)
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "web"}, r))
	return r
}

const middlewareRefAnnotation = "ipam.runetes.dev/traefik-middleware"

// middlewareRef is an AllowListPatch that depends on the Middleware the sample generates: it marks
// the routes that have one, and reverts when the Middleware is gone. The field is a map key, which
// server-side apply can own and give back; the filter on spec.rules is not (see the docs).
func middlewareRef(ns string) *ipamv1alpha1.AllowListPatch {
	p := &ipamv1alpha1.AllowListPatch{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "traefik-middleware-ref"}}
	p.Spec.TargetRef = ipamv1alpha1.TargetRef{
		APIVersion: "gateway.networking.k8s.io/v1", Kind: "HTTPRoute",
		Selector: &metav1.LabelSelector{MatchLabels: scopeLabels(ns)},
	}
	p.Spec.Match = `lookup("traefik.io/v1alpha1", "Middleware", .self.metadata.namespace, .self.metadata.name).?metadata.name.orValue("") == .self.metadata.name`
	p.Spec.Patch.Raw = []byte(`{"metadata":{"annotations":{"` + middlewareRefAnnotation + `":".self.metadata.name"}}}`)
	p.Spec.OnRemoval = ipamv1alpha1.OnRemovalRevert
	return p
}

func awaitRouteAnnotation(t *testing.T, c client.Client, ns, want string) {
	t.Helper()
	eventually(t, "annotation "+middlewareRefAnnotation, func() error {
		if got := getRoute(t, c, ns).GetAnnotations()[middlewareRefAnnotation]; got != want {
			return &mismatch{got: got, want: want}
		}
		return nil
	})
}

func awaitPatchedEntries(t *testing.T, c client.Client, p *ipamv1alpha1.AllowListPatch, what string, check func([]ipamv1alpha1.PatchedObject) bool) []ipamv1alpha1.PatchedObject {
	t.Helper()
	var got []ipamv1alpha1.PatchedObject
	eventually(t, "status.patched: "+what, func() error {
		cur := &ipamv1alpha1.AllowListPatch{}
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(p), cur))
		if got = cur.Status.Patched; !check(got) {
			return &mismatch{got: fmt.Sprintf("%d entries", len(got)), want: what}
		}
		return nil
	})
	return got
}

// pairOptions make the dependency visible within a test: a missing object is waited for for 100 ms,
// and what is looked up is read again after 300 ms.
var pairOptions = generic.Options{LookupTTL: 300 * time.Millisecond, LookupMissingRetry: 100 * time.Millisecond}

// TestPatchWaitsForTheGeneratedObject: the Patch is created first. It does not apply while the
// Middleware does not exist (no dangling reference), and applies soon after the Generate creates it.
func TestPatchWaitsForTheGeneratedObject(t *testing.T) {
	// The resync is an hour away: only the retry for an object that is not there yet can bring the
	// Patch back.
	c, ns, _, run := startTraefik(t, generic.Options{LookupTTL: time.Hour, LookupMissingRetry: 100 * time.Millisecond})
	patch := middlewareRef(ns)
	create(t, c, patch)
	mark := run.reqs.mark()
	awaitRead(t, run.reqs, mark, routePath(ns, "web"))
	awaitRouteAnnotation(t, c, ns, "")
	for _, w := range run.reqs.writesSince(mark) {
		assert.NotContains(t, w, "httproutes", "nothing is applied to the route while the Middleware does not exist")
	}

	g := loadNamespacedGenerate(t, "traefik-middleware.yaml", ns)
	create(t, c, g)

	awaitMiddleware(t, c, ns, "web")
	awaitRouteAnnotation(t, c, ns, "web")
	entries := awaitPatchedEntries(t, c, patch, "one Applied", func(e []ipamv1alpha1.PatchedObject) bool {
		return len(e) == 1 && e[0].State == ipamv1alpha1.TrackedObjectApplied
	})
	assert.Equal(t, "web", entries[0].Name)
}

// pair creates the Generate and the Patch and waits until the route refers to the Middleware.
func pair(t *testing.T) (c client.Client, ns string, g *ipamv1alpha1.AllowListGenerate, p *ipamv1alpha1.AllowListPatch, run *running, start map[string]string) {
	t.Helper()
	c, ns, route, run := startTraefik(t, pairOptions)
	start = route.GetAnnotations()
	g, p = loadNamespacedGenerate(t, "traefik-middleware.yaml", ns), middlewareRef(ns)
	require.NoError(t, c.Create(context.Background(), g))
	require.NoError(t, c.Create(context.Background(), p))
	t.Cleanup(func() {
		_ = c.Delete(context.Background(), g)
		_ = c.Delete(context.Background(), p)
	})
	awaitMiddleware(t, c, ns, "web")
	awaitRouteAnnotation(t, c, ns, "web")
	return c, ns, g, p, run, start
}

// TestDeletingThePatchRevertsItAndKeepsTheMiddleware (#1328): the Patch takes back what it wrote; the
// Generate's object stays.
func TestDeletingThePatchRevertsItAndKeepsTheMiddleware(t *testing.T) {
	c, ns, _, p, _, start := pair(t)

	require.NoError(t, c.Delete(context.Background(), p))

	awaitRouteAnnotation(t, c, ns, "")
	assert.Equal(t, start, getRoute(t, c, ns).GetAnnotations())
	assert.NotNil(t, middleware(t, c, ns, "web"))
}

// TestDeletingTheGenerateRevertsThePatch (#1328): the Middleware goes with the Generate, and the
// Patch, which depends on it, takes its reference back at its next look; the cluster is as it was.
func TestDeletingTheGenerateRevertsThePatch(t *testing.T) {
	c, ns, g, p, _, start := pair(t)

	require.NoError(t, c.Delete(context.Background(), g))

	awaitNoMiddleware(t, c, ns, "web")
	awaitRouteAnnotation(t, c, ns, "")
	assert.Equal(t, start, getRoute(t, c, ns).GetAnnotations())
	entries := awaitPatchedEntries(t, c, p, "the entry is Reverted", func(e []ipamv1alpha1.PatchedObject) bool {
		return len(e) == 1 && e[0].State == ipamv1alpha1.TrackedObjectReverted
	})
	assert.Equal(t, "web", entries[0].Name)
}

// TestDeletingBothRestoresTheStartState is the human's test (#1328): delete the two objects, in
// either order, and nothing of them is left.
func TestDeletingBothRestoresTheStartState(t *testing.T) {
	for _, first := range []string{"patch first", "generate first"} {
		t.Run(first, func(t *testing.T) {
			c, ns, g, p, _, start := pair(t)
			objs := []client.Object{p, g}
			if first == "generate first" {
				objs = []client.Object{g, p}
			}

			for _, o := range objs {
				require.NoError(t, c.Delete(context.Background(), o))
			}

			awaitNoMiddleware(t, c, ns, "web")
			awaitRouteAnnotation(t, c, ns, "")
			assert.Equal(t, start, getRoute(t, c, ns).GetAnnotations())
			for _, m := range getRoute(t, c, ns).GetManagedFields() {
				assert.NotContains(t, m.Manager, "allowlist-patch", "the controller owns no field of the route")
			}
		})
	}
}

// TestPairIsIdempotent: the same CIDRs in another order write nothing, in the route, the
// Middleware or the statuses.
func TestPairIsIdempotent(t *testing.T) {
	c, ns, g, p, run, _ := pair(t)
	awaitNamespacedStatus(t, c, g, "settled", func(s ipamv1alpha1.AllowListGenerateStatus) bool { return len(s.Generated) == 1 })
	awaitPatchedEntries(t, c, p, "settled", func(e []ipamv1alpha1.PatchedObject) bool { return len(e) == 1 })
	time.Sleep(time.Second) // what the first writes caused is done
	mark := run.reqs.mark()

	setCIDRs(t, c, ns, "office", "10.0.0.0/8", "192.168.0.0/16", "10.0.0.0/8")
	awaitRead(t, run.reqs, mark, routePath(ns, "web"))

	assert.Empty(t, run.reqs.writesSince(mark), "same set, other order: no write")
	assert.Equal(t, []any{"10.0.0.0/8", "192.168.0.0/16"}, nested(t, middleware(t, c, ns, "web"), "spec", "ipAllowList", "sourceRange"))
}
