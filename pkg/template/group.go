package template

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// GroupRules merges what the members of a group contribute into the rules of one Istio
// AuthorizationPolicy, the way the merge key of the hard-coded Istio writer does.
//
// An entry is a map: cidrs (who), hosts (which hosts), paths (which paths; absent or empty is every
// path). Two levels of grouping keep the security boundary of the writer: entries with different
// CIDR sets never share a rule (a CIDR allowed on one host must not gain another), and inside a
// rule the entries of the same hosts are one operation whose paths are the union of theirs, unless
// one of them has no path, which lifts the restriction for those hosts. Operations with the same
// paths are compacted into one, joining their hosts.
//
// An entry without hosts or without CIDRs is left out: a rule without hosts would allow its CIDRs
// on every host of the Gateway.
//
// The result is canonical, whatever the order of the entries and of the lists in them: the rules
// are ordered by their CIDR set, the operations by their paths, and every list is sorted and
// de-duplicated.
func GroupRules(entries []any) ([]any, error) {
	type hostGroup struct {
		hosts        []string
		paths        []string
		unrestricted bool
	}
	type cidrGroup struct {
		cidrs  []string
		byHost map[string]*hostGroup
	}
	byCIDR := map[string]*cidrGroup{}

	for i, e := range entries {
		m, ok := e.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("groupRules: entry %d is a %T, not an object with cidrs, hosts and paths", i, e)
		}
		cidrs, err := stringsOf(m, "cidrs")
		if err != nil {
			return nil, fmt.Errorf("groupRules: entry %d: %w", i, err)
		}
		if cidrs, err = canonicalCIDRs(cidrs); err != nil {
			return nil, fmt.Errorf("groupRules: entry %d: cidrs: %w", i, err)
		}
		hosts, err := stringsOf(m, "hosts")
		if err != nil {
			return nil, fmt.Errorf("groupRules: entry %d: %w", i, err)
		}
		paths, err := stringsOf(m, "paths")
		if err != nil {
			return nil, fmt.Errorf("groupRules: entry %d: %w", i, err)
		}
		hosts = sortedUnique(hosts)
		if len(cidrs) == 0 || len(hosts) == 0 {
			continue
		}
		ck, hk := key(cidrs), key(hosts)
		cg := byCIDR[ck]
		if cg == nil {
			cg = &cidrGroup{cidrs: cidrs, byHost: map[string]*hostGroup{}}
			byCIDR[ck] = cg
		}
		hg := cg.byHost[hk]
		if hg == nil {
			hg = &hostGroup{hosts: hosts}
			cg.byHost[hk] = hg
		}
		if len(paths) == 0 {
			hg.unrestricted = true
		} else {
			hg.paths = append(hg.paths, paths...)
		}
	}

	groups := make([]*cidrGroup, 0, len(byCIDR))
	for _, cg := range byCIDR {
		groups = append(groups, cg)
	}
	slices.SortFunc(groups, func(a, b *cidrGroup) int { return slices.Compare(a.cidrs, b.cidrs) })

	rules := make([]any, 0, len(groups))
	for _, cg := range groups {
		type operation struct{ hosts, paths []string }
		byPaths := map[string]*operation{}
		for _, hg := range cg.byHost {
			var paths []string
			if !hg.unrestricted {
				paths = sortedUnique(hg.paths)
			}
			op := byPaths[key(paths)]
			if op == nil {
				op = &operation{paths: paths}
				byPaths[key(paths)] = op
			}
			op.hosts = append(op.hosts, hg.hosts...)
		}
		ops := make([]*operation, 0, len(byPaths))
		for _, op := range byPaths {
			op.hosts = sortedUnique(op.hosts)
			ops = append(ops, op)
		}
		slices.SortFunc(ops, func(a, b *operation) int { return slices.Compare(a.paths, b.paths) })

		tos := make([]any, len(ops))
		for i, op := range ops {
			attrs := map[string]any{"hosts": anyStrings(op.hosts)}
			if len(op.paths) > 0 {
				attrs["paths"] = anyStrings(op.paths)
			}
			tos[i] = map[string]any{"operation": attrs}
		}
		rules = append(rules, map[string]any{
			"from": []any{map[string]any{"source": map[string]any{"remoteIpBlocks": anyStrings(cg.cidrs)}}},
			"to":   tos,
		})
	}
	return rules, nil
}

// stringsOf reads a list of strings from an entry; a missing or null field is an empty list.
func stringsOf(m map[string]any, field string) ([]string, error) {
	v, ok := m[field]
	if !ok || v == nil {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("%s is a %T, not a list of strings", field, v)
	}
	out := make([]string, len(list))
	for i, e := range list {
		s, ok := e.(string)
		if !ok {
			return nil, fmt.Errorf("%s[%d] is a %T, not a string", field, i, e)
		}
		out[i] = s
	}
	return out, nil
}

func sortedUnique(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return slices.Compact(out)
}

// key joins a sorted list so that two lists have the same key only when they are equal.
func key(list []string) string { return strings.Join(list, "\x00") }

func anyStrings(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}

type warnCtxKey struct{}

// WithWarnings returns a context under which warn(reason, message) calls sink. The controllers pass
// one only while they evaluate the expressions of the target they reconcile, so that the Event of
// a warning goes to that target and not to the other members of its group, whose expressions are
// evaluated as well.
func WithWarnings(ctx context.Context, sink func(reason, message string)) context.Context {
	return context.WithValue(ctx, warnCtxKey{}, sink)
}

func warnFrom(ctx context.Context, reason, message string) {
	if sink, _ := ctx.Value(warnCtxKey{}).(func(reason, message string)); sink != nil {
		sink(reason, message)
	}
}
