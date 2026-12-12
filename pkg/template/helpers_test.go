package template_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

type fakeLookup map[string]map[string]any // "apiVersion|kind|namespace|name" -> object

func (f fakeLookup) Lookup(_ context.Context, apiVersion, kind, namespace, name string) (map[string]any, error) {
	return f[apiVersion+"|"+kind+"|"+namespace+"|"+name], nil
}

func evalWith(t *testing.T, ctx context.Context, expr string, vars template.Vars) any {
	t.Helper()
	e, _ := newEngine(t, nil)
	got, err := e.Eval(ctx, expr, vars)
	require.NoError(t, err, expr)
	return got
}

func TestLookupReturnsTheObjectOrAnEmptyMap(t *testing.T) {
	ctx := template.WithLookup(context.Background(), fakeLookup{
		"gateway.networking.k8s.io/v1|GatewayClass||istio": {"spec": map[string]any{"controllerName": "istio.io/gateway-controller"}},
	})
	const expr = `lookup("gateway.networking.k8s.io/v1", "GatewayClass", "", %q).?spec.controllerName.orValue("") == "istio.io/gateway-controller"`

	assert.Equal(t, true, evalWith(t, ctx, strings.Replace(expr, "%q", `"istio"`, 1), nil))
	assert.Equal(t, false, evalWith(t, ctx, strings.Replace(expr, "%q", `"gone"`, 1), nil), "a missing object is an empty map, so the optional chain is empty")
	assert.Equal(t, "istio.io/gateway-controller", evalWith(t, ctx, `lookup("gateway.networking.k8s.io/v1", "GatewayClass", "istio").spec.controllerName`, nil),
		"the three-argument form is for cluster-scoped kinds")
}

func TestLookupWithoutAReaderIsAnError(t *testing.T) {
	e, _ := newEngine(t, nil)

	_, err := e.Eval(context.Background(), `lookup("v1", "Namespace", "", "x")`, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "lookup is not available")
}

func TestLabelSafeIsTheWritersFunction(t *testing.T) {
	long := strings.Repeat("a", 70)

	assert.Equal(t, "a_b", evalWith(t, context.Background(), `labelSafe("a/b")`, nil))
	got := evalWith(t, context.Background(), `labelSafe("`+long+`")`, nil).(string)
	assert.Len(t, got, 63)
	assert.Equal(t, template.LabelSafe(long), got)
}

func TestNameOverloads(t *testing.T) {
	ctx := context.Background()

	assert.Equal(t, "gw-route", evalWith(t, ctx, `name(["gw", "route"])`, nil))
	withPaths := evalWith(t, ctx, `name(["gw", "route"], ["/b", "/a", "/a"])`, nil).(string)
	assert.Regexp(t, `^gw-route-[0-9a-f]{8}$`, withPaths)
	assert.Equal(t, withPaths, evalWith(t, ctx, `name(["gw", "route"], ["/a", "/b"])`, nil), "the discriminators are sorted and de-duplicated")
	assert.Equal(t, "gw-route", evalWith(t, ctx, `name(["gw", "route"], [])`, nil), "no discriminator, no suffix")
	assert.NotEqual(t, withPaths, evalWith(t, ctx, `name(["gw", "route"], ["/a/b"])`, nil))
	assert.Regexp(t, `^team\.gw\.route\.[0-9a-f]{8}$`, evalWith(t, ctx, `name("team.gw.route", ["p", "team", "gw", "route"])`, nil))
	long := evalWith(t, ctx, `name("`+strings.Repeat("x", 300)+`", ["id"])`, nil).(string)
	assert.LessOrEqual(t, len(long), 253)
	assert.Regexp(t, `\.[0-9a-f]{8}$`, long, "the hash is never cut")
}

func ruleWith(matches ...any) map[string]any { return map[string]any{"matches": matches} }

func pathMatch(typ, value string) map[string]any {
	p := map[string]any{"value": value}
	if typ != "" {
		p["type"] = typ
	}
	return map[string]any{"path": p}
}

func TestIstioPathsTranslatesTheMatches(t *testing.T) {
	ctx := context.Background()
	rule := ruleWith(pathMatch("PathPrefix", "/a"), pathMatch("Exact", "/b"), pathMatch("RegularExpression", "/c.*"), pathMatch("", "/"), map[string]any{"method": "GET"})

	got := evalWith(t, ctx, `istioPaths(.item)`, template.Vars{"item": rule})

	assert.Equal(t, []any{"/a", "/a/*", "/b", "/*"}, got, "regular expressions are skipped, a match without a path adds nothing")
	assert.Equal(t, []any{}, evalWith(t, ctx, `istioPaths(.item)`, template.Vars{"item": map[string]any{}}))
}

func TestIstioPathsSupportedIsFalseWhereAPolicyWithoutPathsWouldWiden(t *testing.T) {
	ctx := context.Background()
	supported := func(rule map[string]any) any {
		return evalWith(t, ctx, `istioPathsSupported(.item)`, template.Vars{"item": rule})
	}

	assert.Equal(t, true, supported(map[string]any{}), "no matches: every path")
	assert.Equal(t, true, supported(ruleWith(map[string]any{"method": "GET"})), "no path in the matches: every path")
	assert.Equal(t, true, supported(ruleWith(pathMatch("PathPrefix", "/a"), pathMatch("RegularExpression", "/c.*"))), "one translated path is a restriction")
	assert.Equal(t, false, supported(ruleWith(pathMatch("RegularExpression", "/c.*"))), "only a regular expression: no path to write, and none would allow all")
	assert.Equal(t, false, supported(ruleWith(pathMatch("RegularExpression", "/a"), pathMatch("RegularExpression", "/b"))))
}

func route(ns, name string, hostnames []any, parents ...any) map[string]any {
	return map[string]any{
		"apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute",
		"metadata": map[string]any{"namespace": ns, "name": name},
		"spec":     map[string]any{"hostnames": hostnames, "parentRefs": parents},
	}
}

func gateway(ns, name string, listeners ...any) map[string]any {
	return map[string]any{
		"apiVersion": "gateway.networking.k8s.io/v1", "kind": "Gateway",
		"metadata": map[string]any{"namespace": ns, "name": name},
		"spec":     map[string]any{"listeners": listeners},
	}
}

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

func TestGatewayParentsAreTheDistinctGatewaysSorted(t *testing.T) {
	r := route("team", "web", nil,
		map[string]any{"name": "b"},
		map[string]any{"name": "a", "namespace": "infra"},
		map[string]any{"name": "svc", "kind": "Service", "group": ""},
		map[string]any{"name": "b", "sectionName": "https"},
	)

	got := evalWith(t, context.Background(), `gatewayParents(.self)`, template.Vars{"self": r})

	assert.Equal(t, []any{
		map[string]any{"namespace": "infra", "name": "a"},
		map[string]any{"namespace": "team", "name": "b"},
	}, got)
}

func TestGatewayHostnamesFollowTheAttachmentRules(t *testing.T) {
	all := map[string]any{"namespaces": map[string]any{"from": "All"}}
	selector := map[string]any{"namespaces": map[string]any{"from": "Selector", "selector": map[string]any{"matchLabels": map[string]any{"team": "a"}}}}
	none := map[string]any{"namespaces": map[string]any{"from": "None"}}
	ctx := template.WithLookup(context.Background(), fakeLookup{
		"v1|Namespace||team-a": {"metadata": map[string]any{"labels": map[string]any{"team": "a"}}},
		"v1|Namespace||team-b": {"metadata": map[string]any{"labels": map[string]any{"team": "b"}}},
	})
	parent := map[string]any{"name": "gw", "namespace": "infra"}
	hosts := []any{"app.example.com", "*.example.org", "other.test"}
	cases := []struct {
		name      string
		routeNS   string
		listeners []any
		want      []any
	}{
		{"Same namespace is the default: another namespace is refused", "team-a", []any{listener("http", "", nil)}, []any{}},
		{"Same namespace accepts its own", "infra", []any{listener("http", "", nil)}, []any{"*.example.org", "app.example.com", "other.test"}},
		{"All accepts any namespace", "team-a", []any{listener("http", "", all)}, []any{"*.example.org", "app.example.com", "other.test"}},
		{"None accepts nothing", "infra", []any{listener("http", "", none)}, []any{}},
		{"Selector reads the labels of the route namespace", "team-a", []any{listener("http", "", selector)}, []any{"*.example.org", "app.example.com", "other.test"}},
		{"Selector that does not match", "team-b", []any{listener("http", "", selector)}, []any{}},
		{"listener hostnames intersect: the more specific is kept", "team-a", []any{listener("http", "*.example.com", all)}, []any{"app.example.com"}},
		{"wildcards of both sides", "team-a", []any{listener("http", "www.example.org", all)}, []any{"www.example.org"}},
		{"the listeners are unioned", "team-a", []any{listener("a", "app.example.com", all), listener("b", "other.test", all)}, []any{"app.example.com", "other.test"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := evalWith(t, ctx, `gatewayHostnames(.route, .gw)`, template.Vars{"route": route(tc.routeNS, "web", hosts, parent), "gw": gateway("infra", "gw", tc.listeners...)})

			assert.Equal(t, tc.want, got)
		})
	}
}

func TestGatewayHostnamesOfARouteWithoutHostnamesOrAMissingGatewayAreNone(t *testing.T) {
	ctx := context.Background()
	parent := map[string]any{"name": "gw", "namespace": "infra"}
	gw := gateway("infra", "gw", listener("http", "", map[string]any{"namespaces": map[string]any{"from": "All"}}))

	assert.Equal(t, []any{}, evalWith(t, ctx, `gatewayHostnames(.route, .gw)`, template.Vars{"route": route("a", "web", nil, parent), "gw": gw}))
	assert.Equal(t, []any{}, evalWith(t, ctx, `gatewayHostnames(.route, .gw)`, template.Vars{"route": route("a", "web", []any{"x.test"}, parent), "gw": map[string]any{}}))
}

func TestOnlyHTTPAndHTTPSListenersCarryHTTPRoutes(t *testing.T) {
	ctx := context.Background()
	httpRouteKinds := map[string]any{
		"namespaces": map[string]any{"from": "All"},
		"kinds":      []any{map[string]any{"kind": "HTTPRoute"}},
	}
	tcp := listener("tcp", "", httpRouteKinds)
	tcp["protocol"] = "TCP"
	udp := listener("udp", "", httpRouteKinds)
	udp["protocol"] = "UDP"
	https := listener("https", "secure.test", httpRouteKinds)
	https["protocol"] = "HTTPS"
	parent := map[string]any{"name": "gw", "namespace": "infra"}
	vars := func(l ...any) template.Vars {
		return template.Vars{"route": route("a", "web", []any{"secure.test", "plain.test"}, parent), "gw": gateway("infra", "gw", l...)}
	}

	assert.Equal(t, []any{}, evalWith(t, ctx, `gatewayHostnames(.route, .gw)`, vars(tcp, udp)), "allowedRoutes.kinds does not make a TCP or UDP listener carry an HTTPRoute")
	assert.Equal(t, []any{"secure.test"}, evalWith(t, ctx, `gatewayHostnames(.route, .gw)`, vars(tcp, https)))
}

func TestSectionNameAndPortSelectTheListeners(t *testing.T) {
	ctx := context.Background()
	all := map[string]any{"namespaces": map[string]any{"from": "All"}}
	gw := gateway("infra", "gw", listener("a", "a.test", all), listener("b", "b.test", all))
	parent := map[string]any{"name": "gw", "namespace": "infra", "sectionName": "b"}

	got := evalWith(t, ctx, `gatewayHostnames(.route, .gw)`, template.Vars{"route": route("x", "web", []any{"a.test", "b.test"}, parent), "gw": gw})

	assert.Equal(t, []any{"b.test"}, got)
}
