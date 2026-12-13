package generic_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
)

// The generate controller tests write kinds the API server does not know: the Gateway API kinds the
// samples target, and the Istio AuthorizationPolicy they generate. They are installed once with a
// schema that keeps every field, since what is tested is what the controller writes, not what the
// vendors' schemas accept.

var (
	kindsOnce sync.Once
	kindsErr  error
)

const (
	gatewayGroup = "gateway.networking.k8s.io"
	istioGroup   = "security.istio.io"
	istioClass   = "istio.io/gateway-controller"
	managedBy    = "ingress-allowlisting-controller"
)

var (
	gatewayGVK      = schema.GroupVersionKind{Group: gatewayGroup, Version: "v1", Kind: "Gateway"}
	gatewayClassGVK = schema.GroupVersionKind{Group: gatewayGroup, Version: "v1", Kind: "GatewayClass"}
	httpRouteGVK    = schema.GroupVersionKind{Group: gatewayGroup, Version: "v1", Kind: "HTTPRoute"}
	policyGVK       = schema.GroupVersionKind{Group: istioGroup, Version: "v1", Kind: "AuthorizationPolicy"}
	middlewareGVK   = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "Middleware"}
)

func crdOf(gvk schema.GroupVersionKind, plural string, scope apiextensionsv1.ResourceScope) *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		// The k8s.io groups are protected: a CRD in one needs the annotation, whatever its schema.
		ObjectMeta: metav1.ObjectMeta{Name: plural + "." + gvk.Group, Annotations: map[string]string{"api-approved.kubernetes.io": "unapproved, a test double"}},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: gvk.Group,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: gvk.Kind, Plural: plural, ListKind: gvk.Kind + "List", Singular: plural},
			Scope: scope,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: gvk.Version, Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: new(true),
				}},
			}},
		},
	}
}

// installKinds installs the kinds of the generate tests on the shared API server.
func installKinds(t *testing.T) {
	t.Helper()
	cfg := sharedAPI(t)
	kindsOnce.Do(func() {
		_, kindsErr = envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{CRDs: []*apiextensionsv1.CustomResourceDefinition{
			crdOf(gatewayGVK, "gateways", apiextensionsv1.NamespaceScoped),
			crdOf(gatewayClassGVK, "gatewayclasses", apiextensionsv1.ClusterScoped),
			crdOf(httpRouteGVK, "httproutes", apiextensionsv1.NamespaceScoped),
			crdOf(policyGVK, "authorizationpolicies", apiextensionsv1.NamespaceScoped),
			crdOf(middlewareGVK, "middlewares", apiextensionsv1.NamespaceScoped),
		}})
	})
	require.NoError(t, kindsErr)
}

// loadGenerate reads a sample of config/samples/parity into the generate object it holds, named
// uniquely so that the objects of two tests never collide, and scoped to the targets of one test
// by a label selector on `parity-test: <scope>`.
func loadGenerate(t *testing.T, file, scope string) *ipamv1alpha1.ClusterAllowListGenerate {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "samples", "parity", file))
	require.NoError(t, err)
	g := &ipamv1alpha1.ClusterAllowListGenerate{}
	require.NoError(t, yaml.UnmarshalStrict(raw, g), file)
	g.Name = scope + "-" + g.Name
	g.Spec.TargetRef.Selector = &metav1.LabelSelector{MatchLabels: scopeLabels(scope)}
	return g
}

func object(gvk schema.GroupVersionKind, ns, name string, labels, annotations map[string]string, spec map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace(ns)
	u.SetName(name)
	u.SetLabels(labels)
	u.SetAnnotations(annotations)
	if spec != nil {
		u.Object["spec"] = spec
	}
	return u
}

// newGatewayClass creates a GatewayClass of the controller, unique to the test.
func newGatewayClass(t *testing.T, c client.Client, prefix, controller string) string {
	t.Helper()
	name := testID(prefix)
	create(t, c, object(gatewayClassGVK, "", name, nil, nil, map[string]any{"controllerName": controller}))
	return name
}

// allowedFromAll is the allowedRoutes of a listener that accepts the routes of every namespace.
var allowedFromAll = map[string]any{"namespaces": map[string]any{"from": "All"}}

func listener(name, hostname string, allowed map[string]any) map[string]any {
	l := map[string]any{"name": name, "protocol": "HTTP", "port": int64(80)}
	if hostname != "" {
		l["hostname"] = hostname
	}
	if allowed != nil {
		l["allowedRoutes"] = allowed
	}
	return l
}

// newGateway creates a Gateway of the test scope.
func newGateway(t *testing.T, c client.Client, ns, name, scope, class string, annotations map[string]string, listeners ...any) *unstructured.Unstructured {
	t.Helper()
	if len(listeners) == 0 {
		listeners = []any{listener("http", "", allowedFromAll)}
	}
	gw := object(gatewayGVK, ns, name, scopeLabels(scope), annotations, map[string]any{"gatewayClassName": class, "listeners": listeners})
	create(t, c, gw)
	return gw
}

// parentRef names a Gateway.
func parentRef(ns, name string) map[string]any {
	ref := map[string]any{"name": name}
	if ns != "" {
		ref["namespace"] = ns
	}
	return ref
}

// prefixRule is an HTTPRoute rule that matches the path prefixes.
func prefixRule(paths ...string) map[string]any {
	matches := make([]any, len(paths))
	for i, p := range paths {
		matches[i] = map[string]any{"path": map[string]any{"type": "PathPrefix", "value": p}}
	}
	return map[string]any{"matches": matches}
}

// newRoute creates an HTTPRoute of the test scope.
func newRoute(t *testing.T, c client.Client, ns, name, scope string, annotations map[string]string, hostnames []any, parents []any, rules ...any) *unstructured.Unstructured {
	t.Helper()
	route := object(httpRouteGVK, ns, name, scopeLabels(scope), annotations, map[string]any{"hostnames": hostnames, "parentRefs": parents, "rules": rules})
	create(t, c, route)
	return route
}

// updateObject reads the object again, applies change and writes it, again from a new read when the
// object changed in between: the controller writes the objects it generates (an apply, then the
// cleanup of what its create left in managedFields), so a test that edits one races those writes.
func updateObject(t *testing.T, c client.Client, o *unstructured.Unstructured, change func(*unstructured.Unstructured)) {
	t.Helper()
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(o.GroupVersionKind())
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(o), got); err != nil {
			return err
		}
		change(got)
		return c.Update(context.Background(), got)
	}))
}

// policy reads an AuthorizationPolicy, nil when it does not exist.
func policy(t *testing.T, c client.Client, ns, name string) *unstructured.Unstructured {
	t.Helper()
	p := &unstructured.Unstructured{}
	p.SetGroupVersionKind(policyGVK)
	err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, p)
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(t, err)
	return p
}

// policiesOf lists the AuthorizationPolicies of a namespace by name.
func policiesOf(t *testing.T, c client.Client, ns string) []string {
	t.Helper()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{Group: istioGroup, Version: "v1", Kind: "AuthorizationPolicyList"})
	require.NoError(t, c.List(context.Background(), list, client.InNamespace(ns)))
	names := make([]string, 0, len(list.Items))
	for _, p := range list.Items {
		names = append(names, p.GetName())
	}
	return names
}

// awaitPolicy waits until the policy exists, and returns it.
func awaitPolicy(t *testing.T, c client.Client, ns, name string) *unstructured.Unstructured {
	t.Helper()
	var p *unstructured.Unstructured
	eventually(t, fmt.Sprintf("AuthorizationPolicy %s/%s", ns, name), func() error {
		if p = policy(t, c, ns, name); p == nil {
			return &mismatch{got: "no policy", want: "a policy"}
		}
		return nil
	})
	return p
}

// awaitNoPolicy waits until the policy does not exist.
func awaitNoPolicy(t *testing.T, c client.Client, ns, name string) {
	t.Helper()
	eventually(t, fmt.Sprintf("AuthorizationPolicy %s/%s is gone", ns, name), func() error {
		if policy(t, c, ns, name) != nil {
			return &mismatch{got: "a policy", want: "none"}
		}
		return nil
	})
}

// awaitPolicies waits until the namespace holds exactly the policies.
func awaitPolicies(t *testing.T, c client.Client, ns string, want ...string) {
	t.Helper()
	eventually(t, "the AuthorizationPolicies of "+ns, func() error {
		got := policiesOf(t, c, ns)
		if len(got) != len(want) {
			return &mismatch{got: fmt.Sprint(got), want: fmt.Sprint(want)}
		}
		for _, w := range want {
			found := false
			for _, g := range got {
				found = found || g == w
			}
			if !found {
				return &mismatch{got: fmt.Sprint(got), want: fmt.Sprint(want)}
			}
		}
		return nil
	})
}

// remoteIPBlocks and hostsOf read what a policy allows.
func remoteIPBlocks(t *testing.T, p *unstructured.Unstructured) []any {
	t.Helper()
	v, _, err := unstructured.NestedSlice(p.Object, "spec", "rules")
	require.NoError(t, err)
	require.NotEmpty(t, v)
	from, _, _ := unstructured.NestedSlice(v[0].(map[string]any), "from")
	require.NotEmpty(t, from)
	blocks, _, _ := unstructured.NestedSlice(from[0].(map[string]any), "source", "remoteIpBlocks")
	return blocks
}

func operationOf(t *testing.T, p *unstructured.Unstructured) map[string]any {
	t.Helper()
	rules, _, err := unstructured.NestedSlice(p.Object, "spec", "rules")
	require.NoError(t, err)
	require.NotEmpty(t, rules)
	to, _, _ := unstructured.NestedSlice(rules[0].(map[string]any), "to")
	require.NotEmpty(t, to)
	op, _, _ := unstructured.NestedMap(to[0].(map[string]any), "operation")
	return op
}

// generateStatus reads the status of a ClusterAllowListGenerate.
func generateStatus(t *testing.T, c client.Client, name string) ipamv1alpha1.AllowListGenerateStatus {
	t.Helper()
	g := &ipamv1alpha1.ClusterAllowListGenerate{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: name}, g))
	return g.Status
}

// awaitGenerateStatus waits until check accepts the status of the generate object, and returns it.
func awaitGenerateStatus(t *testing.T, c client.Client, name, what string, check func(ipamv1alpha1.AllowListGenerateStatus) bool) ipamv1alpha1.AllowListGenerateStatus {
	t.Helper()
	var st ipamv1alpha1.AllowListGenerateStatus
	eventually(t, "status of "+name+": "+what, func() error {
		st = generateStatus(t, c, name)
		if !check(st) {
			return &mismatch{got: fmt.Sprintf("%d generated, %d matched", len(st.Generated), st.MatchedTargets), want: what}
		}
		return nil
	})
	return st
}

// awaitNamespacedStatus is awaitGenerateStatus for an AllowListGenerate.
func awaitNamespacedStatus(t *testing.T, c client.Client, g *ipamv1alpha1.AllowListGenerate, what string, check func(ipamv1alpha1.AllowListGenerateStatus) bool) ipamv1alpha1.AllowListGenerateStatus {
	t.Helper()
	var st ipamv1alpha1.AllowListGenerateStatus
	eventually(t, "status of "+g.Name+": "+what, func() error {
		got := &ipamv1alpha1.AllowListGenerate{}
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(g), got))
		if st = got.Status; !check(st) {
			return &mismatch{got: fmt.Sprintf("%d generated", len(st.Generated)), want: what}
		}
		return nil
	})
	return st
}

// generatedNames lists the names in status.generated.
func generatedNames(st ipamv1alpha1.AllowListGenerateStatus) []string {
	var names []string
	for _, g := range st.Generated {
		names = append(names, g.Name)
	}
	return names
}
