package template

import (
	"context"
	"fmt"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/checker"
	"github.com/google/cel-go/common/types"
)

// Type is the static result type of an expression, reduced to what a JSON value can be.
type Type string

// The types an expression can be known to evaluate to. TypeDyn is what depends on the data (a
// variable is dynamic): it fits every field.
const (
	TypeString Type = "string"
	TypeInt    Type = "int"
	TypeUint   Type = "uint"
	TypeDouble Type = "double"
	TypeBool   Type = "bool"
	TypeList   Type = "list"
	TypeMap    Type = "map"
	TypeNull   Type = "null"
	TypeDyn    Type = "dyn"
)

// Analysis is what the type checker knows about an expression before it runs.
type Analysis struct {
	// Type is the result type, TypeDyn when it is not known.
	Type Type
	// MinCost is the estimated cost of the cheapest evaluation, whatever the data: the part the
	// expression costs on its own, with every list and map of the data taken as empty.
	MinCost uint64
}

// Analyze compiles expr with the named variables declared, without evaluating it, and returns what
// is known about the result. It fails when the expression does not compile and when its estimated
// minimal cost is above the cost limit: it would fail at every reconcile. A cost that depends on the
// size of a list or a map of the data is not estimated, the controller meets the limit at run time.
func (e *Engine) Analyze(expr string, names ...string) (Analysis, error) {
	env, ast, err := e.check(context.Background(), expr, names)
	if err != nil {
		return Analysis{}, err
	}
	cost, err := env.EstimateCost(ast, noSizeHints{})
	if err != nil {
		return Analysis{}, fmt.Errorf("estimate the cost of %q: %w", expr, err)
	}
	if cost.Min > e.costLimit {
		return Analysis{}, fmt.Errorf("%q costs at least %d, above the cost limit %d (--allowlist-patch-cel-cost-limit)", expr, cost.Min, e.costLimit)
	}
	return Analysis{Type: typeOf(ast.OutputType()), MinCost: cost.Min}, nil
}

// check type checks expr in the base environment extended with the variables and the functions
// bound to ctx.
func (e *Engine) check(ctx context.Context, expr string, names []string) (*cel.Env, *cel.Ast, error) {
	opts := make([]cel.EnvOption, 0, len(names)+1)
	for _, n := range names {
		opts = append(opts, cel.Variable(n, cel.DynType))
	}
	opts = append(opts, e.findAllCIDRS(ctx))
	opts = append(opts, e.helpers(ctx)...)
	env, err := e.base.Extend(opts...)
	if err != nil {
		return nil, nil, fmt.Errorf("template: extend the CEL environment: %w", err)
	}
	ast, issues := env.Compile(expr)
	if issues != nil && issues.Err() != nil {
		return nil, nil, fmt.Errorf("compile %q: %w", expr, issues.Err())
	}
	return env, ast, nil
}

func typeOf(t *cel.Type) Type {
	switch t.Kind() {
	case types.StringKind:
		return TypeString
	case types.IntKind:
		return TypeInt
	case types.UintKind:
		return TypeUint
	case types.DoubleKind:
		return TypeDouble
	case types.BoolKind:
		return TypeBool
	case types.ListKind:
		return TypeList
	case types.MapKind:
		return TypeMap
	case types.NullTypeKind:
		return TypeNull
	}
	return TypeDyn // dyn, optionals, bytes, durations...: not compared with a schema
}

// noSizeHints estimates nothing about the size of the data, so the cost is that of the expression.
type noSizeHints struct{}

func (noSizeHints) EstimateSize(checker.AstNode) *checker.SizeEstimate { return nil }

func (noSizeHints) EstimateCallCost(string, string, *checker.AstNode, []checker.AstNode) *checker.CallEstimate {
	return nil
}
