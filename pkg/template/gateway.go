package template

import (
	"context"
	"fmt"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	gatewayApiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// The Gateway API and Istio helpers: what the hard-coded Istio writers know about HTTPRoutes,
// Gateways and AuthorizationPolicy paths, as functions of plain objects.

// GatewayRef names a Gateway a route attaches to.
type GatewayRef struct {
	Namespace string
	Name      string
}

// GatewayParents returns the Gateways an HTTPRoute (as an unstructured map) has a parentRef to,
// sorted and without duplicates: a parentRef without kind or group is a Gateway, one without
// namespace is in the route's namespace, and Services and other kinds are left out.
func GatewayParents(route map[string]any) ([]GatewayRef, error) {
	r, err := toHTTPRoute(route)
	if err != nil {
		return nil, err
	}
	var out []GatewayRef
	for _, ref := range r.Spec.ParentRefs {
		if ref.Kind != nil && *ref.Kind != "Gateway" {
			continue
		}
		if ref.Group != nil && *ref.Group != gatewayApiv1.GroupName {
			continue
		}
		ns := r.Namespace
		if ref.Namespace != nil {
			ns = string(*ref.Namespace)
		}
		out = append(out, GatewayRef{Namespace: ns, Name: string(ref.Name)})
	}
	slices.SortFunc(out, func(a, b GatewayRef) int {
		if c := strings.Compare(a.Namespace, b.Namespace); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return slices.Compact(out), nil
}

// GatewayHostnames returns the hostnames of route the Gateway gw routes for it, over every parentRef
// of the route to that Gateway, sorted and without duplicates. It follows the Gateway API
// attachment rules on the listeners the parentRef targets (sectionName, port): allowedRoutes.kinds,
// allowedRoutes.namespaces (Same, All, None, Selector: the labels of the route's namespace are read
// through lookup) and the hostnames of the listeners, which a route hostname must intersect (the
// more specific of the two is kept). A route the Gateway does not accept, and a route without
// hostnames, yield none: an Istio AuthorizationPolicy targets the Gateway by host, so a policy for
// hostnames the Gateway does not route for the route would allow its CIDRs on other routes' hosts.
func GatewayHostnames(ctx context.Context, route, gw map[string]any) ([]string, error) {
	if len(gw) == 0 {
		return []string{}, nil // the Gateway does not exist
	}
	r, err := toHTTPRoute(route)
	if err != nil {
		return nil, err
	}
	g := &gatewayApiv1.Gateway{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(gw, g); err != nil {
		return nil, fmt.Errorf("gatewayHostnames: the Gateway is not a Gateway: %w", err)
	}
	var hostnames []string
	for _, ref := range r.Spec.ParentRefs {
		if ref.Kind != nil && *ref.Kind != "Gateway" || ref.Group != nil && *ref.Group != gatewayApiv1.GroupName {
			continue
		}
		ns := r.Namespace
		if ref.Namespace != nil {
			ns = string(*ref.Namespace)
		}
		if string(ref.Name) != g.Name || ns != g.Namespace {
			continue
		}
		hosts, err := hostnamesOnParentRef(ctx, r, ref, g)
		if err != nil {
			return nil, err
		}
		hostnames = append(hostnames, hosts...)
	}
	slices.Sort(hostnames)
	return append([]string{}, slices.Compact(hostnames)...), nil
}

func toHTTPRoute(route map[string]any) (*gatewayApiv1.HTTPRoute, error) {
	r := &gatewayApiv1.HTTPRoute{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(route, r); err != nil {
		return nil, fmt.Errorf("the route is not an HTTPRoute: %w", err)
	}
	return r, nil
}

// hostnamesOnParentRef is the hostnames of the route on the listeners ref targets; none when the
// listeners do not allow the route or none of its hostnames matches theirs.
func hostnamesOnParentRef(ctx context.Context, route *gatewayApiv1.HTTPRoute, ref gatewayApiv1.ParentReference, gw *gatewayApiv1.Gateway) ([]string, error) {
	var listeners []gatewayApiv1.Listener
	for _, l := range gw.Spec.Listeners {
		if ref.SectionName != nil && l.Name != *ref.SectionName {
			continue
		}
		if ref.Port != nil && l.Port != *ref.Port {
			continue
		}
		if !listenerAllowsHTTPRoute(l) {
			continue
		}
		ok, err := listenerAllowsNamespace(ctx, l, route.Namespace, gw.Namespace)
		if err != nil {
			return nil, err
		}
		if ok {
			listeners = append(listeners, l)
		}
	}
	return attachedHostnames(route.Spec.Hostnames, listeners), nil
}

// attachedHostnames returns the route hostnames the listeners match, as Gateway API defines it
// (HTTPRouteSpec.Hostnames): a listener without hostname matches all of them; otherwise each route
// hostname intersecting the listener's gives the more specific of the two.
func attachedHostnames(routeHostnames []gatewayApiv1.Hostname, listeners []gatewayApiv1.Listener) []string {
	var out []string
	for _, l := range listeners {
		for _, h := range routeHostnames {
			if l.Hostname == nil || *l.Hostname == "" {
				out = append(out, string(h))
				continue
			}
			if match, ok := intersectHostnames(string(*l.Hostname), string(h)); ok {
				out = append(out, match)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// intersectHostnames returns the hostname matched by both a listener hostname and a route hostname,
// either of which may be a wildcard (*.suffix, a suffix match of one or more labels): the more
// specific one.
func intersectHostnames(listener, route string) (string, bool) {
	lWild, rWild := strings.HasPrefix(listener, "*."), strings.HasPrefix(route, "*.")
	switch {
	case !lWild && !rWild:
		return route, listener == route
	case lWild && !rWild:
		return route, strings.HasSuffix(route, listener[1:])
	case !lWild && rWild:
		return listener, strings.HasSuffix(listener, route[1:])
	default:
		lSuffix, rSuffix := listener[1:], route[1:]
		switch {
		case lSuffix == rSuffix || strings.HasSuffix(rSuffix, lSuffix):
			return route, true
		case strings.HasSuffix(lSuffix, rSuffix):
			return listener, true
		}
		return "", false
	}
}

// listenerAllowsHTTPRoute applies the protocol of the listener, which carries HTTPRoutes for HTTP
// and HTTPS only (a TCP or UDP listener never does, whatever allowedRoutes.kinds says), and then
// allowedRoutes.kinds, which narrows it.
func listenerAllowsHTTPRoute(l gatewayApiv1.Listener) bool {
	if l.Protocol != gatewayApiv1.HTTPProtocolType && l.Protocol != gatewayApiv1.HTTPSProtocolType {
		return false
	}
	if l.AllowedRoutes == nil || len(l.AllowedRoutes.Kinds) == 0 {
		return true
	}
	for _, k := range l.AllowedRoutes.Kinds {
		group := gatewayApiv1.GroupName
		if k.Group != nil {
			group = string(*k.Group)
		}
		if group == gatewayApiv1.GroupName && k.Kind == "HTTPRoute" {
			return true
		}
	}
	return false
}

// listenerAllowsNamespace applies allowedRoutes.namespaces (default Same). Only Selector reads the
// labels of the route's namespace.
func listenerAllowsNamespace(ctx context.Context, l gatewayApiv1.Listener, routeNS, gatewayNS string) (bool, error) {
	from := gatewayApiv1.NamespacesFromSame
	var selector *metav1.LabelSelector
	if l.AllowedRoutes != nil && l.AllowedRoutes.Namespaces != nil {
		if l.AllowedRoutes.Namespaces.From != nil {
			from = *l.AllowedRoutes.Namespaces.From
		}
		selector = l.AllowedRoutes.Namespaces.Selector
	}
	switch from {
	case gatewayApiv1.NamespacesFromAll:
		return true, nil
	case gatewayApiv1.NamespacesFromSame:
		return routeNS == gatewayNS, nil
	case gatewayApiv1.NamespacesFromSelector:
		if selector == nil {
			return false, nil
		}
		sel, err := metav1.LabelSelectorAsSelector(selector)
		if err != nil {
			return false, nil // an invalid selector accepts nothing
		}
		ns, err := lookupFrom(ctx, "v1", "Namespace", "", routeNS)
		if err != nil {
			return false, err
		}
		meta, _ := ns["metadata"].(map[string]any)
		set := labels.Set{}
		if l, ok := meta["labels"].(map[string]any); ok {
			for k, v := range l {
				if s, ok := v.(string); ok {
					set[k] = s
				}
			}
		}
		return sel.Matches(set), nil
	default: // None, or a value this version does not know
		return false, nil
	}
}

// IstioPathsSupported reports whether the paths of a rule can be written as an Istio policy without
// widening it. It is false for a rule whose path matches cannot be translated (all regular
// expressions): the paths IstioPaths returns for it are empty, and a policy with no path allows its
// CIDRs on every path of the hosts, more than the rule does. A rule without matches, or whose
// matches have no path, is true: it matches every path.
func IstioPathsSupported(rule map[string]any) (bool, error) {
	paths, err := IstioPaths(rule)
	if err != nil || len(paths) > 0 {
		return err == nil, err
	}
	matches, _ := rule["matches"].([]any)
	for _, m := range matches {
		match, _ := m.(map[string]any)
		if p, ok := match["path"].(map[string]any); ok {
			if _, has := p["value"].(string); has {
				return false, nil
			}
		}
	}
	return true, nil
}

// IstioPaths translates the matches of one HTTPRoute rule (the rule as an unstructured map) into the
// paths of an Istio AuthorizationPolicy operation: PathPrefix /a gives /a and /a/*, PathPrefix /
// gives /*, Exact /a gives /a, and a RegularExpression match is skipped (Istio has no equivalent).
// A match without a path adds nothing. The order is the order of the matches.
func IstioPaths(rule map[string]any) ([]string, error) {
	paths := []string{}
	matches, _ := rule["matches"].([]any)
	for i, m := range matches {
		match, _ := m.(map[string]any)
		p, ok := match["path"].(map[string]any)
		if !ok {
			continue
		}
		value, ok := p["value"].(string)
		if !ok {
			continue
		}
		kind := string(gatewayApiv1.PathMatchPathPrefix) // the default of the Gateway API
		if t, has := p["type"]; has {
			if kind, ok = t.(string); !ok {
				return nil, fmt.Errorf("istioPaths: matches[%d].path.type is not a string", i)
			}
		}
		switch gatewayApiv1.PathMatchType(kind) {
		case gatewayApiv1.PathMatchPathPrefix:
			if value == "/" {
				paths = append(paths, "/*")
			} else {
				paths = append(paths, value, value+"/*")
			}
		case gatewayApiv1.PathMatchExact:
			paths = append(paths, value)
		}
	}
	return paths, nil
}
