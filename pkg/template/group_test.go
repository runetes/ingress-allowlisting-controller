package template_test

import (
	"context"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

// entry is what a member of a group contributes: who may reach which hosts, on which paths (none
// is every path).
func entry(cidrs, hosts, paths []string) any {
	e := map[string]any{"cidrs": toAny(cidrs), "hosts": toAny(hosts)}
	if paths != nil {
		e["paths"] = toAny(paths)
	}
	return e
}

func toAny(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

func rule(cidrs []string, tos ...any) map[string]any {
	return map[string]any{
		"from": []any{map[string]any{"source": map[string]any{"remoteIpBlocks": toAny(cidrs)}}},
		"to":   tos,
	}
}

func to(hosts []string, paths ...string) any {
	op := map[string]any{"hosts": toAny(hosts)}
	if len(paths) > 0 {
		op["paths"] = toAny(paths)
	}
	return map[string]any{"operation": op}
}

func TestGroupRulesSameCIDRSetIsOneRuleWithBothHosts(t *testing.T) {
	got, err := template.GroupRules([]any{
		entry([]string{"1.2.3.4/32"}, []string{"b.example.com"}, nil),
		entry([]string{"1.2.3.4/32"}, []string{"a.example.com"}, nil),
	})

	require.NoError(t, err)
	assert.Equal(t, []any{rule([]string{"1.2.3.4/32"}, to([]string{"a.example.com", "b.example.com"}))}, got,
		"same CIDR set, one rule; the hosts have the same (no) paths, so one operation")
}

func TestGroupRulesCompactsOperationsOfTheSamePaths(t *testing.T) {
	got, err := template.GroupRules([]any{
		entry([]string{"1.2.3.4/32"}, []string{"host-a.example.com"}, []string{"/*"}),
		entry([]string{"1.2.3.4/32"}, []string{"host-b.example.com"}, []string{"/*"}),
	})

	require.NoError(t, err)
	assert.Equal(t, []any{rule([]string{"1.2.3.4/32"}, to([]string{"host-a.example.com", "host-b.example.com"}, "/*"))}, got)
}

func TestGroupRulesDifferentCIDRSetsNeverShareARule(t *testing.T) {
	got, err := template.GroupRules([]any{
		entry([]string{"5.6.7.8/32"}, []string{"svc-b.example.com"}, nil),
		entry([]string{"1.2.3.4/32"}, []string{"svc-a.example.com"}, nil),
	})

	require.NoError(t, err)
	assert.Equal(t, []any{
		rule([]string{"1.2.3.4/32"}, to([]string{"svc-a.example.com"})),
		rule([]string{"5.6.7.8/32"}, to([]string{"svc-b.example.com"})),
	}, got, "one rule per CIDR set, ordered by the set")
}

func TestGroupRulesPathsOfTheSameHostsAreCollapsedAndDeduplicated(t *testing.T) {
	got, err := template.GroupRules([]any{
		entry([]string{"1.2.3.4/32"}, []string{"a.example.com"}, []string{"/health", "/health/*"}),
		entry([]string{"1.2.3.4/32"}, []string{"a.example.com"}, []string{"/api", "/api/*", "/health"}),
	})

	require.NoError(t, err)
	assert.Equal(t, []any{rule([]string{"1.2.3.4/32"}, to([]string{"a.example.com"}, "/api", "/api/*", "/health", "/health/*"))}, got)
}

func TestGroupRulesAnUnrestrictedEntryLiftsThePathsOfItsHosts(t *testing.T) {
	got, err := template.GroupRules([]any{
		entry([]string{"1.2.3.4/32"}, []string{"shared.example.com"}, nil),
		entry([]string{"1.2.3.4/32"}, []string{"shared.example.com"}, []string{"/api", "/api/*"}),
	})

	require.NoError(t, err)
	assert.Equal(t, []any{rule([]string{"1.2.3.4/32"}, to([]string{"shared.example.com"}))}, got,
		"the host-granularity member wins: no path restriction for the host")
}

func TestGroupRulesLeavesOutEntriesWithoutHostsOrCIDRs(t *testing.T) {
	got, err := template.GroupRules([]any{
		entry([]string{"1.2.3.4/32"}, []string{"svc-a.example.com"}, nil),
		entry([]string{"0.0.0.0/0"}, []string{}, nil),
		entry([]string{}, []string{"nobody.example.com"}, nil),
	})

	require.NoError(t, err)
	assert.Equal(t, []any{rule([]string{"1.2.3.4/32"}, to([]string{"svc-a.example.com"}))}, got,
		"a rule without hosts would allow its CIDRs on every host of the Gateway")

	none, err := template.GroupRules([]any{entry([]string{"0.0.0.0/0"}, []string{}, nil)})
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestGroupRulesNormalisesCIDRs(t *testing.T) {
	got, err := template.GroupRules([]any{
		entry([]string{"10.0.0.1", "10.0.0.1/32", "192.168.0.0/16"}, []string{"a.example.com"}, nil),
		entry([]string{"192.168.0.0/16", "10.0.0.1/32"}, []string{"b.example.com"}, nil),
	})

	require.NoError(t, err)
	assert.Equal(t, []any{rule([]string{"10.0.0.1/32", "192.168.0.0/16"}, to([]string{"a.example.com", "b.example.com"}))}, got)
}

func TestGroupRulesRejectsWhatIsNotAnEntry(t *testing.T) {
	for name, entries := range map[string][]any{
		"not a map":      {"x"},
		"cidrs a string": {map[string]any{"cidrs": "1.2.3.4/32", "hosts": []any{"a"}}},
		"bad cidr":       {map[string]any{"cidrs": []any{"nope"}, "hosts": []any{"a"}}},
		"host a number":  {map[string]any{"cidrs": []any{"1.2.3.4/32"}, "hosts": []any{1}}},
	} {
		_, err := template.GroupRules(entries)
		assert.Error(t, err, name)
	}
}

// The output is canonical: the order of the entries, and of the values inside them, never reaches it.
func TestGroupRulesIsIndependentOfInputOrder(t *testing.T) {
	entries := []any{
		entry([]string{"10.0.0.0/8", "192.168.0.0/16"}, []string{"a.example.com", "b.example.com"}, []string{"/a", "/a/*"}),
		entry([]string{"192.168.0.0/16", "10.0.0.0/8"}, []string{"c.example.com"}, []string{"/a/*", "/a"}),
		entry([]string{"1.2.3.4/32"}, []string{"d.example.com"}, nil),
		entry([]string{"1.2.3.4/32"}, []string{"d.example.com"}, []string{"/x"}),
		entry([]string{"5.6.7.8/32"}, []string{"e.example.com"}, []string{"/y"}),
		entry([]string{"5.6.7.8/32"}, []string{"f.example.com"}, []string{"/y"}),
	}
	want, err := template.GroupRules(entries)
	require.NoError(t, err)
	wantHash, err := template.Hash(want)
	require.NoError(t, err)
	rng := rand.New(rand.NewSource(1))

	for range 50 {
		shuffled := make([]any, len(entries))
		copy(shuffled, entries)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		for _, e := range shuffled {
			for _, field := range []string{"cidrs", "hosts", "paths"} {
				if l, ok := e.(map[string]any)[field].([]any); ok {
					rng.Shuffle(len(l), func(i, j int) { l[i], l[j] = l[j], l[i] })
				}
			}
		}
		got, err := template.GroupRules(shuffled)
		require.NoError(t, err)
		gotHash, err := template.Hash(got)
		require.NoError(t, err)
		require.Equal(t, wantHash, gotHash)
	}
}

func TestGroupRulesFromCEL(t *testing.T) {
	got := evalWith(t, context.Background(), `groupRules([{"cidrs": ["10.0.0.0/8"], "hosts": ["a.example.com"], "paths": []}])`, nil)

	assert.Equal(t, []any{rule([]string{"10.0.0.0/8"}, to([]string{"a.example.com"}))}, got)
}

func TestWarnRecordsAWarningAndReturnsTrue(t *testing.T) {
	var got [][2]string
	ctx := template.WithWarnings(context.Background(), func(reason, message string) { got = append(got, [2]string{reason, message}) })

	assert.Equal(t, true, evalWith(t, ctx, `warn("InvalidMergeKey", "key \"X\" is not a name")`, nil))
	assert.Equal(t, "invalid", evalWith(t, ctx, `("A" == "a" || !warn("R", "m")) ? "valid" : "invalid"`, nil),
		"!warn() is false: `valid || !warn(...)` is the idiom for a check that reports what fails")
	assert.Equal(t, "valid", evalWith(t, ctx, `("a" == "a" || !warn("never", "m")) ? "valid" : "invalid"`, nil), "no warning for a valid value")

	assert.Equal(t, [][2]string{{"InvalidMergeKey", `key "X" is not a name`}, {"R", "m"}}, got)
}

func TestWarnWithoutASinkDoesNothing(t *testing.T) {
	assert.Equal(t, true, evalWith(t, context.Background(), `warn("R", "m")`, nil), "the groupBy of the other members of a group is evaluated without a sink")
}

func TestGroupKeyIsAVariable(t *testing.T) {
	e, _ := newEngine(t, nil)
	got, err := e.Eval(context.Background(), `.groupKey + ":" + string(size(.group))`, template.Vars{"group": []any{1, 2}, "groupKey": "k"})

	require.NoError(t, err)
	assert.Equal(t, "k:2", got)
}
