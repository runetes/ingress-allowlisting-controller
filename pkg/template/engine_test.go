package template_test

import (
	"context"
	"errors"
	"math/rand"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

// fakeResolver answers findAllCIDRS with fixed groups, in the order given: tests shuffle that
// order to prove the engine, not the resolver, makes the output canonical.
type fakeResolver struct {
	groups [][]string
	err    error

	mu    sync.Mutex
	calls []map[string]any
}

func (f *fakeResolver) FindAllCIDRs(_ context.Context, self map[string]any) ([][]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, self)
	return f.groups, f.err
}

func fakeIngress() map[string]any {
	return map[string]any{
		"apiVersion": "networking.k8s.io/v1",
		"kind":       "Ingress",
		"metadata": map[string]any{
			"name":      "web",
			"namespace": "shop",
			"annotations": map[string]any{
				"ipam.runetes.dev/allowlist-group": "office,vpn",
			},
		},
	}
}

func newEngine(t *testing.T, groups [][]string) (*template.Engine, *fakeResolver) {
	t.Helper()
	r := &fakeResolver{groups: groups}
	e, err := template.New(template.Config{Resolver: r, CostLimit: 1_000_000})
	require.NoError(t, err)
	return e, r
}

const humanExample = `join(flatten(findAllCIDRS(.self)), ",")`

func TestHumanExampleRendersAgainstAnIngress(t *testing.T) {
	e, r := newEngine(t, [][]string{{"10.0.0.0/8", "192.168.0.0/16"}, {"172.16.0.0/12"}})

	got, err := e.Eval(context.Background(), humanExample, template.Vars{"self": fakeIngress()})

	require.NoError(t, err)
	assert.Equal(t, "10.0.0.0/8,192.168.0.0/16,172.16.0.0/12", got)
	require.Len(t, r.calls, 1)
	assert.Equal(t, "web", r.calls[0]["metadata"].(map[string]any)["name"], "the resolver sees the target")
}

func TestWholeFieldKeepsItsType(t *testing.T) {
	e, _ := newEngine(t, [][]string{{"10.0.0.0/8"}, {"192.168.0.0/16"}})
	vars := template.Vars{"self": fakeIngress()}

	list, err := e.Eval(context.Background(), `flatten(findAllCIDRS(.self))`, vars)
	require.NoError(t, err)
	assert.Equal(t, []any{"10.0.0.0/8", "192.168.0.0/16"}, list)

	n, err := e.Eval(context.Background(), `1 + 2`, vars)
	require.NoError(t, err)
	assert.Equal(t, int64(3), n)

	b, err := e.Eval(context.Background(), `.self.kind == "Ingress"`, vars)
	require.NoError(t, err)
	assert.Equal(t, true, b)

	m, err := e.Eval(context.Background(), `{"a": [1, "x"], "b": {"c": true}}`, vars)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"a": []any{int64(1), "x"}, "b": map[string]any{"c": true}}, m)
}

func TestRenderWalksTheTreeAndKeepsKeysLiteral(t *testing.T) {
	e, _ := newEngine(t, [][]string{{"10.0.0.0/8"}})
	tree := map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]any{
				"nginx.ingress.kubernetes.io/whitelist-source-range": humanExample,
			},
		},
		"spec": map[string]any{
			"rules":    []any{`.self.metadata.name`, `"fixed"`},
			"replicas": int64(2),
			"enabled":  true,
			"nothing":  nil,
		},
	}

	got, err := e.Render(context.Background(), tree, template.Vars{"self": fakeIngress()})

	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]any{
				"nginx.ingress.kubernetes.io/whitelist-source-range": "10.0.0.0/8",
			},
		},
		"spec": map[string]any{
			"rules":    []any{"web", "fixed"},
			"replicas": int64(2),
			"enabled":  true,
			"nothing":  nil,
		},
	}, got)
}

func TestLoopVariablesAreNamedForWhatTheyAre(t *testing.T) {
	e, _ := newEngine(t, nil)
	got, err := e.Eval(context.Background(), `.self.metadata.name + "-" + string(.index) + "-" + .item + "-" + .group`,
		template.Vars{"self": fakeIngress(), "index": 2, "item": "rule", "group": "g"})

	require.NoError(t, err)
	assert.Equal(t, "web-2-rule-g", got)
}

func TestCIDRsVariableIsCanonical(t *testing.T) {
	e, _ := newEngine(t, nil)
	got, err := e.Eval(context.Background(), `join(.cidrs, ",")`,
		template.Vars{"cidrs": []string{"192.168.0.0/16", "10.1.1.1", "10.1.1.1/32", "192.168.0.0/16"}})

	require.NoError(t, err)
	assert.Equal(t, "10.1.1.1/32,192.168.0.0/16", got)
}

func TestMemberFormsOfJoinAndFlattenStillWork(t *testing.T) {
	e, _ := newEngine(t, [][]string{{"10.0.0.0/8"}, {"192.168.0.0/16"}})
	got, err := e.Eval(context.Background(), `findAllCIDRS(.self).flatten().join(";")`, template.Vars{"self": fakeIngress()})

	require.NoError(t, err)
	assert.Equal(t, "10.0.0.0/8;192.168.0.0/16", got)
}

func TestDocumentedSortAndDistinctOverTheFlattenedList(t *testing.T) {
	e, _ := newEngine(t, [][]string{{"192.168.0.0/16", "10.0.0.0/8"}, {"10.0.0.0/8"}})
	got, err := e.Eval(context.Background(), `join(flatten(findAllCIDRS(.self)).sort().distinct(), ",")`, template.Vars{"self": fakeIngress()})

	require.NoError(t, err)
	assert.Equal(t, "10.0.0.0/8,192.168.0.0/16", got)
}

func TestVariableOutsideTheScopeDoesNotCompile(t *testing.T) {
	e, _ := newEngine(t, nil)

	_, err := e.Eval(context.Background(), `.item`, template.Vars{"self": fakeIngress()})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "item")
}

func TestValidateChecksWithoutEvaluating(t *testing.T) {
	e, r := newEngine(t, nil)

	require.NoError(t, e.Validate(humanExample, "self"))
	assert.Error(t, e.Validate(`findAllCIDR(.self)`, "self"), "a typo is an error, never a literal string")
	assert.Error(t, e.Validate(`.item`, "self"))
	assert.Empty(t, r.calls)
}

func TestCostLimitStopsARunawayExpression(t *testing.T) {
	r := &fakeResolver{}
	e, err := template.New(template.Config{Resolver: r, CostLimit: 10})
	require.NoError(t, err)

	_, err = e.Eval(context.Background(), `[1,2,3,4,5,6,7,8,9,10].map(x, [x, x].map(y, y + 1))`, template.Vars{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "cost")
}

func TestNewRejectsAZeroCostLimitAndANilResolver(t *testing.T) {
	_, err := template.New(template.Config{Resolver: &fakeResolver{}})
	assert.Error(t, err)
	_, err = template.New(template.Config{CostLimit: 1})
	assert.Error(t, err)
}

func TestResolverErrorFailsTheEvaluation(t *testing.T) {
	e, r := newEngine(t, nil)
	r.err = errors.New("group office not found")

	_, err := e.Eval(context.Background(), humanExample, template.Vars{"self": fakeIngress()})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "group office not found")
}

func TestInvalidCIDRFromTheResolverIsAnError(t *testing.T) {
	e, _ := newEngine(t, [][]string{{"10.0.0.0/8", "not-a-cidr"}})

	_, err := e.Eval(context.Background(), humanExample, template.Vars{"self": fakeIngress()})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "not-a-cidr")
}

func TestCancelledContextStopsEvaluation(t *testing.T) {
	e, _ := newEngine(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := e.Eval(ctx, `1 + 1`, template.Vars{})

	assert.Error(t, err)
}

func TestConcurrentRendersShareAnEngine(t *testing.T) {
	e, _ := newEngine(t, [][]string{{"10.0.0.0/8"}})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := e.Eval(context.Background(), humanExample, template.Vars{"self": fakeIngress()})
			assert.NoError(t, err)
			assert.Equal(t, "10.0.0.0/8", got)
		}()
	}
	wg.Wait()
}

// The idempotence requirement: the same logical CIDRs in any order render the same bytes and the
// same hash, so a reconcile whose output is unchanged writes nothing.

func shuffled[T any](rng *rand.Rand, in []T) []T {
	out := append([]T(nil), in...)
	rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}

func renderBytes(t *testing.T, groups [][]string) ([]byte, string) {
	t.Helper()
	e, _ := newEngine(t, groups)
	tree := map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{"range": humanExample}},
		"spec":     map[string]any{"sourceRanges": `flatten(findAllCIDRS(.self))`},
	}
	out, err := e.Render(context.Background(), tree, template.Vars{"self": fakeIngress()})
	require.NoError(t, err)
	b, err := template.Marshal(out)
	require.NoError(t, err)
	h, err := template.Hash(out)
	require.NoError(t, err)
	return b, h
}

func TestOutputIsIdenticalWhateverTheCIDROrder(t *testing.T) {
	office := []string{"10.0.0.0/8", "192.168.0.0/16", "2001:DB8::/32", "172.16.0.1"}
	remote := []string{"203.0.113.0/24", "198.51.100.0/24", "2001:db8:1::/48"}
	vpn := []string{"100.64.0.0/10", "10.0.0.0/8"}
	wantBytes, wantHash := renderBytes(t, [][]string{office, remote, vpn})

	for seed := int64(0); seed < 25; seed++ {
		rng := rand.New(rand.NewSource(seed))
		cases := map[string][][]string{
			"inside one CIDRs object": {shuffled(rng, office), remote, vpn},
			"a remote source":         {office, shuffled(rng, remote), vpn},
			"across CIDRs objects":    shuffled(rng, [][]string{office, remote, vpn}),
			"everything":              shuffled(rng, [][]string{shuffled(rng, office), shuffled(rng, remote), shuffled(rng, vpn)}),
			"duplicates":              {office, remote, vpn, shuffled(rng, vpn), append(shuffled(rng, office), "172.16.0.1/32")},
		}
		for name, groups := range cases {
			gotBytes, gotHash := renderBytes(t, groups)
			assert.Equal(t, string(wantBytes), string(gotBytes), "%s, seed %d", name, seed)
			assert.Equal(t, wantHash, gotHash, "%s, seed %d", name, seed)
		}
	}
}

func TestHashChangesWithTheContent(t *testing.T) {
	_, a := renderBytes(t, [][]string{{"10.0.0.0/8"}})
	_, b := renderBytes(t, [][]string{{"10.0.0.0/8", "192.168.0.0/16"}})

	assert.NotEqual(t, a, b)
	assert.Regexp(t, `^[0-9a-f]{64}$`, a)
}

func TestHashAndMarshalDoNotDependOnMapOrder(t *testing.T) {
	m := map[string]any{}
	for _, k := range []string{"z", "a", "m", "b", "q", "c", "x"} {
		m[k] = map[string]any{"v": k, "l": []any{k}}
	}
	first, err := template.Hash(m)
	require.NoError(t, err)
	for i := 0; i < 20; i++ {
		again, err := template.Hash(m)
		require.NoError(t, err)
		assert.Equal(t, first, again)
	}
}
