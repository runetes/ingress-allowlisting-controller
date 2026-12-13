// Package template evaluates the CEL expressions of AllowListPatch and AllowListGenerate objects.
//
// A field value is one CEL expression, with no wrapper: its result keeps its CEL type (a list stays
// a list). Map keys are literal; string values are expressions, so a literal string is written as
// a CEL string literal ("Ingress"). Numbers, booleans and null pass through.
//
// The output is canonical: findAllCIDRS returns sorted, de-duplicated, normalised lists and
// Marshal sorts map keys, so the same logical input renders the same bytes and Hash.
package template

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/common/types/traits"
	"github.com/google/cel-go/ext"
)

// Variable names an expression can use, written with a leading dot (.self).
const (
	VarSelf  = "self"  // the target object, as an unstructured map
	VarCIDRs = "cidrs" // list<string>, canonicalised on the way in
	VarItem  = "item"  // the current foreach item
	VarIndex = "index" // the current foreach index
	// VarGroup is list<object>: the members of the group being generated (the targets that share a
	// groupBy value), ordered by namespace and name. A target generated alone is a group of itself.
	VarGroup = "group"
	// VarGroupKey is the groupBy value of the group, "" for a target generated alone.
	VarGroupKey = "groupKey"
)

// Vars binds variable names to values. Only the names present are declared to the expression, so
// `.item` does not compile where no foreach is running.
type Vars map[string]any

// Resolver answers findAllCIDRS. It returns one list per group named by the object, and may have
// side effects (missing-group Events and metrics). The engine canonicalises what it returns.
type Resolver interface {
	FindAllCIDRs(ctx context.Context, self map[string]any) ([][]string, error)
}

// Config configures an Engine.
type Config struct {
	Resolver Resolver
	// CostLimit caps the estimated cost of one evaluation; it is the controller's --cel-cost-limit.
	CostLimit uint64
}

// Engine compiles and evaluates expressions. It is safe for concurrent use.
type Engine struct {
	base      *cel.Env
	resolver  Resolver
	costLimit uint64
}

// New builds an Engine. The environment holds ext.Lists, ext.Strings, ext.Encoders,
// cel.OptionalTypes and the global aliases join and flatten.
func New(cfg Config) (*Engine, error) {
	if cfg.Resolver == nil {
		return nil, errors.New("template: a resolver is required")
	}
	if cfg.CostLimit == 0 {
		return nil, errors.New("template: the cost limit must be greater than zero")
	}
	base, err := cel.NewEnv(
		ext.Lists(),
		ext.Strings(),
		ext.Encoders(),
		ext.Bindings(),
		cel.OptionalTypes(),
		globalJoinAndFlatten(),
		failFunctions(),
	)
	if err != nil {
		return nil, fmt.Errorf("template: build the CEL environment: %w", err)
	}
	return &Engine{base: base, resolver: cfg.Resolver, costLimit: cfg.CostLimit}, nil
}

// Validate compiles expr with the named variables declared, without evaluating it.
func (e *Engine) Validate(expr string, names ...string) error {
	_, err := e.compile(context.Background(), expr, names)
	return err
}

// Eval evaluates one expression and returns its result as plain Go values (string, int64, uint64,
// float64, bool, nil, []any, map[string]any).
func (e *Engine) Eval(ctx context.Context, expr string, vars Vars) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(vars))
	activation := make(map[string]any, len(vars))
	for name, v := range vars {
		if name == VarCIDRs {
			c, err := canonicalVar(v)
			if err != nil {
				return nil, err
			}
			v = c
		}
		names = append(names, name)
		activation[name] = v
	}
	prg, err := e.compile(ctx, expr, names)
	if err != nil {
		return nil, err
	}
	out, _, err := prg.ContextEval(ctx, activation)
	if err != nil {
		return nil, fmt.Errorf("evaluate %q: %w", expr, err)
	}
	return toNative(out)
}

// Render returns a copy of tree with every string value replaced by its evaluation. Maps and lists
// are walked recursively, map keys are kept, other scalars pass through.
func (e *Engine) Render(ctx context.Context, tree any, vars Vars) (any, error) {
	switch n := tree.(type) {
	case string:
		return e.Eval(ctx, n, vars)
	case map[string]any:
		out := make(map[string]any, len(n))
		for k, v := range n {
			r, err := e.Render(ctx, v, vars)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			out[k] = r
		}
		return out, nil
	case []any:
		out := make([]any, len(n))
		for i, v := range n {
			r, err := e.Render(ctx, v, vars)
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}
			out[i] = r
		}
		return out, nil
	default:
		return tree, nil
	}
}

func canonicalVar(v any) ([]string, error) {
	list, ok := v.([]string)
	if !ok {
		return nil, fmt.Errorf("variable %q must be a []string, got %T", VarCIDRs, v)
	}
	return canonicalCIDRs(list)
}

// compile extends the base environment with the variables and findAllCIDRS bound to ctx.
func (e *Engine) compile(ctx context.Context, expr string, names []string) (cel.Program, error) {
	opts := make([]cel.EnvOption, 0, len(names)+1)
	for _, n := range names {
		opts = append(opts, cel.Variable(n, cel.DynType))
	}
	opts = append(opts, e.findAllCIDRS(ctx))
	opts = append(opts, e.helpers(ctx)...)
	env, err := e.base.Extend(opts...)
	if err != nil {
		return nil, fmt.Errorf("template: extend the CEL environment: %w", err)
	}
	ast, issues := env.Compile(expr)
	if issues != nil && issues.Err() != nil {
		return nil, fmt.Errorf("compile %q: %w", expr, issues.Err())
	}
	prg, err := env.Program(ast, cel.CostLimit(e.costLimit), cel.InterruptCheckFrequency(100))
	if err != nil {
		return nil, fmt.Errorf("program %q: %w", expr, err)
	}
	return prg, nil
}

func (e *Engine) findAllCIDRS(ctx context.Context) cel.EnvOption {
	return cel.Function("findAllCIDRS",
		cel.Overload("findAllCIDRS_dyn", []*cel.Type{cel.DynType}, cel.ListType(cel.ListType(cel.StringType)),
			cel.UnaryBinding(func(arg ref.Val) ref.Val {
				native, err := toNative(arg)
				if err != nil {
					return types.NewErr("findAllCIDRS: %v", err)
				}
				self, ok := native.(map[string]any)
				if !ok {
					return types.NewErr("findAllCIDRS: expected the target object, got %T", native)
				}
				groups, err := e.resolver.FindAllCIDRs(ctx, self)
				if err != nil {
					return types.NewErr("findAllCIDRS: %v", err)
				}
				groups, err = canonicalGroups(groups)
				if err != nil {
					return types.NewErr("findAllCIDRS: %v", err)
				}
				out := make([]any, len(groups))
				for i, g := range groups {
					out[i] = g
				}
				return types.DefaultTypeAdapter.NativeToValue(out)
			})))
}

// globalJoinAndFlatten adds join(list, sep) and flatten(list): cel-go has them only as members
// (list.join(sep), list.flatten()).
func globalJoinAndFlatten() cel.EnvOption {
	return cel.Lib(aliasLib{})
}

type aliasLib struct{}

func (aliasLib) LibraryName() string { return "runetes.template.aliases" }

func (aliasLib) ProgramOptions() []cel.ProgramOption { return nil }

func (aliasLib) CompileOptions() []cel.EnvOption {
	return []cel.EnvOption{
		cel.Function("join",
			cel.Overload("join_list_string_global", []*cel.Type{cel.ListType(cel.StringType), cel.StringType}, cel.StringType,
				cel.BinaryBinding(joinList))),
		cel.Function("flatten",
			cel.Overload("flatten_list_global", []*cel.Type{cel.ListType(cel.DynType)}, cel.ListType(cel.DynType),
				cel.UnaryBinding(flattenList))),
	}
}

func joinList(list, sep ref.Val) ref.Val {
	l, ok := list.(traits.Lister)
	s, okSep := sep.(types.String)
	if !ok || !okSep {
		return types.NoSuchOverloadErr()
	}
	out := ""
	for it, i := l.Iterator(), 0; it.HasNext() == types.True; i++ {
		elem, ok := it.Next().(types.String)
		if !ok {
			return types.NewErr("join: element %d is not a string", i)
		}
		if i > 0 {
			out += string(s)
		}
		out += string(elem)
	}
	return types.String(out)
}

// flattenList flattens one level, like list.flatten(): non-list elements are kept as they are.
func flattenList(list ref.Val) ref.Val {
	l, ok := list.(traits.Lister)
	if !ok {
		return types.NoSuchOverloadErr()
	}
	var out []ref.Val
	for it := l.Iterator(); it.HasNext() == types.True; {
		elem := it.Next()
		inner, isList := elem.(traits.Lister)
		if !isList {
			out = append(out, elem)
			continue
		}
		for in := inner.Iterator(); in.HasNext() == types.True; {
			out = append(out, in.Next())
		}
	}
	return types.NewRefValList(types.DefaultTypeAdapter, out)
}

// toNative converts a CEL result to plain Go values.
func toNative(v ref.Val) (any, error) {
	switch x := v.(type) {
	case types.String:
		return string(x), nil
	case types.Int:
		return int64(x), nil
	case types.Uint:
		return uint64(x), nil
	case types.Double:
		return float64(x), nil
	case types.Bool:
		return bool(x), nil
	case types.Null:
		return nil, nil
	case *types.Optional:
		if !x.HasValue() {
			return nil, nil
		}
		return toNative(x.GetValue())
	case traits.Lister:
		out := []any{}
		for it := x.Iterator(); it.HasNext() == types.True; {
			e, err := toNative(it.Next())
			if err != nil {
				return nil, err
			}
			out = append(out, e)
		}
		return out, nil
	case traits.Mapper:
		out := map[string]any{}
		for it := x.Iterator(); it.HasNext() == types.True; {
			k := it.Next()
			key, ok := k.(types.String)
			if !ok {
				return nil, fmt.Errorf("map key %v is a %s, not a string", k, k.Type().TypeName())
			}
			e, err := toNative(x.Get(k))
			if err != nil {
				return nil, err
			}
			out[string(key)] = e
		}
		return out, nil
	default:
		return nil, fmt.Errorf("a %s cannot be written to an object", v.Type().TypeName())
	}
}
