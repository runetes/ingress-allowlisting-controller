package template

import (
	"context"
	"errors"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
)

// Lookuper reads one object of the cluster for the lookup() function. It returns a nil map when the
// object does not exist, and an error only when the read itself failed.
type Lookuper interface {
	Lookup(ctx context.Context, apiVersion, kind, namespace, name string) (map[string]any, error)
}

type lookupCtxKey struct{}

// WithLookup returns a context whose expressions can call lookup(...) through l.
func WithLookup(ctx context.Context, l Lookuper) context.Context {
	return context.WithValue(ctx, lookupCtxKey{}, l)
}

var errNoLookup = errors.New("lookup is not available here")

func lookupFrom(ctx context.Context, apiVersion, kind, namespace, name string) (map[string]any, error) {
	l, _ := ctx.Value(lookupCtxKey{}).(Lookuper)
	if l == nil {
		return nil, errNoLookup
	}
	return l.Lookup(ctx, apiVersion, kind, namespace, name)
}

// helpers declares the functions that need the context of one evaluation or that are not
// expressible in CEL without heavy boilerplate. Each is documented, with the boilerplate it removes
// and its cel-go alternative, in docs/allowlist-patch.md.
func (e *Engine) helpers(ctx context.Context) []cel.EnvOption {
	str, strList, dyn := cel.StringType, cel.ListType(cel.StringType), cel.DynType
	return []cel.EnvOption{
		cel.Function("lookup",
			cel.Overload("lookup_4", []*cel.Type{str, str, str, str}, cel.MapType(str, dyn),
				cel.FunctionBinding(func(args ...ref.Val) ref.Val {
					return lookup(ctx, strs(args)...)
				})),
			cel.Overload("lookup_3", []*cel.Type{str, str, str}, cel.MapType(str, dyn),
				cel.FunctionBinding(func(args ...ref.Val) ref.Val {
					s := strs(args)
					return lookup(ctx, s[0], s[1], "", s[2])
				}))),
		cel.Function("labelSafe",
			cel.Overload("labelSafe_string", []*cel.Type{str}, str,
				cel.UnaryBinding(func(v ref.Val) ref.Val {
					s, ok := v.(types.String)
					if !ok {
						return types.NoSuchOverloadErr()
					}
					return types.String(LabelSafe(string(s)))
				}))),
		cel.Function("name",
			cel.Overload("name_list", []*cel.Type{strList}, str,
				cel.UnaryBinding(func(parts ref.Val) ref.Val {
					p, err := stringList(parts)
					if err != nil {
						return types.NewErr("name: %v", err)
					}
					return types.String(joinName(p))
				})),
			cel.Overload("name_list_list", []*cel.Type{strList, strList}, str,
				cel.BinaryBinding(func(parts, discriminators ref.Val) ref.Val {
					p, err := stringList(parts)
					if err != nil {
						return types.NewErr("name: %v", err)
					}
					d, err := stringList(discriminators)
					if err != nil {
						return types.NewErr("name: %v", err)
					}
					return types.String(joinNameWith(p, d))
				})),
			cel.Overload("name_string_list", []*cel.Type{str, strList}, str,
				cel.BinaryBinding(func(readable, identity ref.Val) ref.Val {
					r, ok := readable.(types.String)
					if !ok {
						return types.NoSuchOverloadErr()
					}
					id, err := stringList(identity)
					if err != nil {
						return types.NewErr("name: %v", err)
					}
					return types.String(hashedName(string(r), id))
				}))),
		cel.Function("istioPaths",
			cel.Overload("istioPaths_dyn", []*cel.Type{dyn}, strList,
				cel.UnaryBinding(func(rule ref.Val) ref.Val {
					native, err := toNative(rule)
					if err != nil {
						return types.NewErr("istioPaths: %v", err)
					}
					m, _ := native.(map[string]any)
					paths, err := IstioPaths(m)
					if err != nil {
						return types.NewErr("%v", err)
					}
					return types.DefaultTypeAdapter.NativeToValue(paths)
				}))),
		cel.Function("istioPathsSupported",
			cel.Overload("istioPathsSupported_dyn", []*cel.Type{dyn}, cel.BoolType,
				cel.UnaryBinding(func(rule ref.Val) ref.Val {
					native, err := toNative(rule)
					if err != nil {
						return types.NewErr("istioPathsSupported: %v", err)
					}
					m, _ := native.(map[string]any)
					ok, err := IstioPathsSupported(m)
					if err != nil {
						return types.NewErr("%v", err)
					}
					return types.Bool(ok)
				}))),
		cel.Function("groupRules",
			cel.Overload("groupRules_list", []*cel.Type{cel.ListType(dyn)}, cel.ListType(dyn),
				cel.UnaryBinding(func(entries ref.Val) ref.Val {
					native, err := toNative(entries)
					if err != nil {
						return types.NewErr("groupRules: %v", err)
					}
					list, _ := native.([]any)
					rules, err := GroupRules(list)
					if err != nil {
						return types.NewErr("%v", err)
					}
					return types.DefaultTypeAdapter.NativeToValue(rules)
				}))),
		cel.Function("merge",
			cel.Overload("merge_map_map", []*cel.Type{cel.MapType(str, dyn), cel.MapType(str, dyn)}, cel.MapType(str, dyn),
				cel.BinaryBinding(func(base, overlay ref.Val) ref.Val {
					b, err := nativeMap(base)
					if err != nil {
						return types.NewErr("merge: %v", err)
					}
					o, err := nativeMap(overlay)
					if err != nil {
						return types.NewErr("merge: %v", err)
					}
					return types.DefaultTypeAdapter.NativeToValue(Merge(b, o))
				}))),
		cel.Function("warn",
			cel.Overload("warn_string_string", []*cel.Type{str, str}, cel.BoolType,
				cel.BinaryBinding(func(reason, message ref.Val) ref.Val {
					r, okR := reason.(types.String)
					m, okM := message.(types.String)
					if !okR || !okM {
						return types.NoSuchOverloadErr()
					}
					warnFrom(ctx, string(r), string(m))
					return types.True
				}))),
		cel.Function("gatewayParents",
			cel.Overload("gatewayParents_dyn", []*cel.Type{dyn}, cel.ListType(cel.MapType(str, str)),
				cel.UnaryBinding(func(route ref.Val) ref.Val {
					m, err := nativeMap(route)
					if err != nil {
						return types.NewErr("gatewayParents: %v", err)
					}
					refs, err := GatewayParents(m)
					if err != nil {
						return types.NewErr("gatewayParents: %v", err)
					}
					out := make([]map[string]string, len(refs))
					for i, r := range refs {
						out[i] = map[string]string{"namespace": r.Namespace, "name": r.Name}
					}
					return types.DefaultTypeAdapter.NativeToValue(out)
				}))),
		cel.Function("gatewayHostnames",
			cel.Overload("gatewayHostnames_dyn_dyn", []*cel.Type{dyn, dyn}, strList,
				cel.BinaryBinding(func(route, gw ref.Val) ref.Val {
					r, err := nativeMap(route)
					if err != nil {
						return types.NewErr("gatewayHostnames: %v", err)
					}
					g, err := nativeMap(gw)
					if err != nil {
						return types.NewErr("gatewayHostnames: %v", err)
					}
					hosts, err := GatewayHostnames(ctx, r, g)
					if err != nil {
						return types.NewErr("%v", err)
					}
					return types.DefaultTypeAdapter.NativeToValue(hosts)
				}))),
	}
}

func lookup(ctx context.Context, s ...string) ref.Val {
	obj, err := lookupFrom(ctx, s[0], s[1], s[2], s[3])
	if err != nil {
		return types.NewErr("lookup(%s, %s, %q, %q): %v", s[0], s[1], s[2], s[3], err)
	}
	if obj == nil {
		obj = map[string]any{}
	}
	return types.DefaultTypeAdapter.NativeToValue(obj)
}

func strs(args []ref.Val) []string {
	out := make([]string, len(args))
	for i, a := range args {
		if s, ok := a.(types.String); ok {
			out[i] = string(s)
		}
	}
	return out
}

func stringList(v ref.Val) ([]string, error) {
	native, err := toNative(v)
	if err != nil {
		return nil, err
	}
	list, ok := native.([]any)
	if !ok {
		return nil, errors.New("expected a list of strings")
	}
	out := make([]string, len(list))
	for i, e := range list {
		s, ok := e.(string)
		if !ok {
			return nil, errors.New("expected a list of strings")
		}
		out[i] = s
	}
	return out, nil
}

func nativeMap(v ref.Val) (map[string]any, error) {
	native, err := toNative(v)
	if err != nil {
		return nil, err
	}
	m, ok := native.(map[string]any)
	if !ok {
		return nil, errors.New("expected an object")
	}
	return m, nil
}
