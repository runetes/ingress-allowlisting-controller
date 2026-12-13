package template_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

// TestAnalyzeTellsTheResultType verifies the static result type of an expression, which the
// admission webhook compares with the schema of the field it renders into. An expression whose
// type depends on the target (a variable is dynamic) is "dyn": it is never refused on its type.
func TestAnalyzeTellsTheResultType(t *testing.T) {
	e, _ := newEngine(t, nil)
	for expr, want := range map[string]template.Type{
		`"Ingress"`:                  template.TypeString,
		`1 + 2`:                      template.TypeInt,
		`2u`:                         template.TypeUint,
		`1.5`:                        template.TypeDouble,
		`true`:                       template.TypeBool,
		`.cidrs.size() > 1`:          template.TypeBool,
		`["a", "b"]`:                 template.TypeList,
		`{"a": "b"}`:                 template.TypeMap,
		`null`:                       template.TypeNull,
		`.self.spec.replicas`:        template.TypeDyn,
		`join(.cidrs, ",")`:          template.TypeString,
		`findAllCIDRS(.self)`:        template.TypeList,
		`.self.spec.type == "Local"`: template.TypeBool,
	} {
		got, err := e.Analyze(expr, "self", "cidrs")
		require.NoError(t, err, expr)
		assert.Equal(t, want, got.Type, expr)
	}
}

func TestAnalyzeRefusesWhatDoesNotCompile(t *testing.T) {
	e, _ := newEngine(t, nil)

	_, err := e.Analyze(`findAllCIDR(.self)`, "self")
	assert.Error(t, err, "a typo")
	_, err = e.Analyze(`.item`, "self")
	assert.Error(t, err, "a variable the scope does not declare")
	_, err = e.Analyze(`"unterminated`, "self")
	assert.Error(t, err, "a syntax error")
}

// TestAnalyzeRefusesAnExpressionThatCannotFitTheCostLimit verifies the estimated cost, a lower bound
// that does not depend on the data, is compared with --allowlist-patch-cel-cost-limit: an
// expression above it fails at every reconcile, so it is refused when written. What depends on the
// size of the target is left to the controller, which meets the limit at run time.
func TestAnalyzeRefusesAnExpressionThatCannotFitTheCostLimit(t *testing.T) {
	r := &fakeResolver{}
	e, err := template.New(template.Config{Resolver: r, CostLimit: 10})
	require.NoError(t, err)

	_, err = e.Analyze(`[1,2,3,4,5,6,7,8,9,10].map(x, [x, x].map(y, y + 1))`, "self")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cost")
	assert.Contains(t, err.Error(), "10", "the limit is named")

	_, err = e.Analyze(`1 + 2`, "self")
	assert.NoError(t, err)
	roomy, err := template.New(template.Config{Resolver: r, CostLimit: 100})
	require.NoError(t, err)
	_, err = roomy.Analyze(`.self.spec.rules.map(r, r.host)`, "self")
	assert.NoError(t, err, "the size of the target is unknown: not refused")
}
