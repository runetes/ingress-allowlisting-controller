package resolvers

import (
	"context"
	"net"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// FindAllGroups resolves the groups object names in its two allowlist annotations, one list of
// CIDRs per group, in the order of the annotations (CIDRs groups, then ClusterCIDRs groups). It is
// what the findAllCIDRS function of the template engine calls.
//
// It does what GetCidrsFromObjectWithCache does around the lookup: an AllowlistGroupNotFound Event
// for a missing group, the missing_cidrs series of the object, and the invalid CIDRs of a group
// left out. An object without either annotation has no groups and no error. As in the hard-coded
// writers, when groups are named but none yields a valid CIDR, the one group returned is
// DenyAllCIDR: an empty allowlist must never read as "allow everyone".
//
// cache is optional and deduplicates the lookups of one reconcile.
func (r *CidrResolver) FindAllGroups(ctx context.Context, object client.Object, cache *ResolutionCache) ([][]string, error) {
	return r.FindGroups(ctx, object, cache, true)
}

// FindGroups is FindAllGroups where report tells whether the side effects happen: the Event for a
// missing group and the missing_cidrs series. A caller that has not decided yet that the object is
// one it acts on (its match expression) asks without them, so an object it leaves alone is not
// reported, and asks again with them once it acts.
func (r *CidrResolver) FindGroups(ctx context.Context, object client.Object, cache *ResolutionCache, report bool) ([][]string, error) {
	kind := metricKind(r.Client, object)
	// The series are rebuilt from the current annotations, as GetCidrsFromObjectWithCache does.
	if report {
		ForgetObject(object.GetNamespace(), kind, object.GetName())
	}
	namespaced, hasNamespaced := object.GetAnnotations()[r.Annotation()]
	clustered, hasClustered := object.GetAnnotations()[r.ClusterAnnotation()]
	if !hasNamespaced && !hasClustered {
		return [][]string{}, nil
	}

	var results []groupResult
	defer func() {
		if report {
			recordGroupMetrics(object.GetNamespace(), kind, object.GetName(), results)
		}
	}()

	var out [][]string
	named := 0
	resolve := func(annotation string, resolver cidrResolver) error {
		for _, name := range strings.Split(annotation, ",") {
			name = strings.TrimSpace(name)
			named++
			ips, notFound, err := resolveName(ctx, object.GetNamespace(), name, resolver, cache)
			if notFound && report {
				notFoundEvent(r.Recorder, r.Client, object, resolver.Kind(), name)
			}
			results = append(results, groupResult{kind: resolver.Kind(), name: name, missing: err != nil || notFound || len(ips) == 0})
			if err != nil {
				return err
			}
			group := []string{}
			for _, ip := range ips {
				_, ipNet, err := net.ParseCIDR(ip)
				if err != nil {
					continue // invalid ranges are skipped, as in the hard-coded writers
				}
				group = append(group, ipNet.String())
			}
			if len(group) > 0 {
				out = append(out, group)
			}
		}
		return nil
	}
	if hasNamespaced {
		if err := resolve(namespaced, &NamespacedCIDRResolver{Client: r.Client}); err != nil {
			return nil, err
		}
	}
	if hasClustered {
		if err := resolve(clustered, &ClusterCIDRResolver{Client: r.Client}); err != nil {
			return nil, err
		}
	}
	if len(out) == 0 && named > 0 {
		return [][]string{{DenyAllCIDR}}, nil
	}
	if out == nil {
		out = [][]string{}
	}
	return out, nil
}
