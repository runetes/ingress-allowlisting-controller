package generic

import (
	"context"
	"fmt"
	"slices"
	"strings"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

// outKey identifies a generated object.
type outKey struct{ apiVersion, kind, namespace, name string }

func (k outKey) String() string {
	if k.namespace == "" {
		return k.kind + " " + k.name
	}
	return k.kind + " " + k.namespace + "/" + k.name
}

// output is one object a target renders to.
type output struct {
	key outKey
	// source is the target, and the foreach item, it was generated for; empty for the object of a group.
	source string
	// group is the groupBy value of the group the object is generated for, empty for the object of
	// one target.
	group string
	// labels are the ownership labels the object carries: the ones that make it ours.
	labels map[string]string
	// obj is the whole object to apply: identity, ownership labels, ownerReference and content.
	obj  map[string]any
	hash string
}

// rendered is what a target renders to: its objects in canonical order.
type rendered []output

func (r rendered) keys() map[outKey]struct{} {
	keys := make(map[outKey]struct{}, len(r))
	for _, o := range r {
		keys[o.key] = struct{}{}
	}
	return keys
}

// item is one iteration of foreach: the variables of the expressions of one object.
type item struct {
	vars template.Vars
	// foreach is true when the item is an element of a foreach: the object is then recorded with
	// its name after the target, since the target has several.
	foreach bool
}

// items expands foreach: one item per element of the list the expression evaluates to, in that
// order; without foreach the one item of the target. With groupBy, a target that is in no group is
// generated alone, as a group of itself (.group holds it, .groupKey is empty).
func (r *generateReconciler) items(ctx context.Context, vars template.Vars) ([]item, error) {
	if r.grouped() {
		alone := make(template.Vars, len(vars)+2)
		for k, v := range vars {
			alone[k] = v
		}
		alone[template.VarGroup], alone[template.VarGroupKey] = []any{vars[template.VarSelf]}, ""
		return []item{{vars: alone}}, nil
	}
	if r.obj.Generate.Foreach == "" {
		return []item{{vars: vars}}, nil
	}
	v, err := r.cfg.Engine.Eval(ctx, r.obj.Generate.Foreach, vars)
	if err != nil {
		return nil, fmt.Errorf("spec.foreach: %w", err)
	}
	list, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("spec.foreach: %q evaluates to a %T, not a list", r.obj.Generate.Foreach, v)
	}
	out := make([]item, len(list))
	for i, it := range list {
		iv := make(template.Vars, len(vars)+2)
		for k, val := range vars {
			iv[k] = val
		}
		iv[template.VarItem], iv[template.VarIndex] = it, int64(i)
		out[i] = item{vars: iv, foreach: true}
	}
	return out, nil
}

// render evaluates the generate object for one target: its objects, sorted by identity. A fail()
// in an expression is returned as a *template.FailError.
func (r *generateReconciler) render(ctx context.Context, target *unstructured.Unstructured, vars template.Vars) (rendered, error) {
	items, err := r.items(ctx, vars)
	if err != nil {
		return nil, err
	}
	outMapping, err := r.resolveOutMapping()
	if err != nil {
		return nil, err
	}
	namespaced := outMapping.Scope.Name() == apimeta.RESTScopeNameNamespace
	if !namespaced && r.obj.Kind.Namespaced() {
		return nil, fmt.Errorf("%s writes in its own namespace and %s is cluster-scoped: use a ClusterAllowListGenerate", r.obj.Kind, r.outGVK.Kind)
	}

	var out rendered
	seen := map[outKey]string{}
	for _, it := range items {
		o, err := r.renderItem(ctx, target, it, namespaced)
		if err != nil {
			return nil, err
		}
		if o.key.name == "" {
			continue // grouped: the template has no object for this target
		}
		if prev, dup := seen[o.key]; dup {
			if prev != o.hash {
				return nil, fmt.Errorf("two items render %s differently: spec.name must differ between the items of a foreach", o.key)
			}
			continue
		}
		seen[o.key] = o.hash
		out = append(out, o)
	}
	slices.SortFunc(out, func(a, b output) int {
		return strings.Compare(a.key.String(), b.key.String())
	})
	return out, nil
}

func (r *generateReconciler) renderItem(ctx context.Context, target *unstructured.Unstructured, it item, namespaced bool) (output, error) {
	name, err := r.evalString(ctx, "spec.name", r.obj.Generate.Name, it.vars)
	if err != nil {
		return output{}, err
	}
	if name == "" {
		if r.grouped() {
			return output{}, nil // no name, no object (see docs/allowlist-patch.md, Grouping)
		}
		return output{}, fmt.Errorf("spec.name: %q evaluates to an empty name", r.obj.Generate.Name)
	}
	namespace := ""
	if namespaced {
		if namespace, err = r.namespaceOf(ctx, target, it.vars); err != nil {
			return output{}, err
		}
	}

	tree, err := r.cfg.Engine.Render(ctx, r.tree, it.vars)
	if err != nil {
		if _, failed := template.AsFail(err); failed {
			return output{}, err
		}
		return output{}, fmt.Errorf("spec.template.%w", err)
	}
	obj, ok := tree.(map[string]any)
	if !ok {
		return output{}, fmt.Errorf("spec.template must render to an object")
	}
	labels := r.ownerLabels(target)
	var owner *unstructured.Unstructured
	if canOwn(target, namespace) {
		owner = target
	}
	if err := r.shape(obj, name, namespace, labels, owner); err != nil {
		return output{}, err
	}
	hash, err := template.Hash(obj)
	if err != nil {
		return output{}, err
	}
	item := ""
	if it.foreach {
		item = name
	}
	return output{
		key:    outKey{apiVersion: r.outGVK.GroupVersion().String(), kind: r.outGVK.Kind, namespace: namespace, name: name},
		source: sourceOf(target, item),
		labels: labels,
		obj:    obj,
		hash:   hash,
	}, nil
}

// namespaceOf is the namespace of an object generated for target: spec.namespace of a
// ClusterAllowListGenerate, else the target's; a namespaced AllowListGenerate writes in its own.
func (r *generateReconciler) namespaceOf(ctx context.Context, target *unstructured.Unstructured, vars template.Vars) (string, error) {
	switch {
	case r.obj.Kind.Namespaced():
		return r.obj.Key.Namespace, nil
	case r.obj.Generate.Namespace != "":
		ns, err := r.evalString(ctx, "spec.namespace", r.obj.Generate.Namespace, vars)
		if err != nil {
			return "", err
		}
		if ns == "" {
			return "", fmt.Errorf("spec.namespace: %q evaluates to an empty namespace", r.obj.Generate.Namespace)
		}
		return ns, nil
	case target.GetNamespace() != "":
		return target.GetNamespace(), nil
	}
	return "", fmt.Errorf("the target is cluster-scoped and %s is namespaced: set spec.namespace", r.outGVK.Kind)
}

func (r *generateReconciler) evalString(ctx context.Context, field, expr string, vars template.Vars) (string, error) {
	v, err := r.cfg.Engine.Eval(ctx, expr, vars)
	if err != nil {
		return "", fmt.Errorf("%s: %w", field, err)
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%s: %q evaluates to a %T, not a string", field, expr, v)
	}
	return s, nil
}

// shape sets what the controller owns in the rendered object: its identity, the ownership labels
// and, when there is an owner, the ownerReference (the object of a group has none). The template may
// add labels and annotations of its own, not touch the rest of metadata.
func (r *generateReconciler) shape(obj map[string]any, name, namespace string, ownership map[string]string, owner *unstructured.Unstructured) error {
	meta := map[string]any{}
	if m, has := obj["metadata"]; has {
		var ok bool
		if meta, ok = m.(map[string]any); !ok {
			return fmt.Errorf("spec.template.metadata must be an object")
		}
	}
	for _, f := range []string{"name", "generateName", "namespace", "ownerReferences"} {
		if _, has := meta[f]; has {
			return fmt.Errorf("spec.template.metadata.%s is set by the controller (spec.name, spec.namespace, the target): remove it", f)
		}
	}
	lbls := map[string]any{}
	if l, has := meta["labels"]; has {
		var ok bool
		if lbls, ok = l.(map[string]any); !ok {
			return fmt.Errorf("spec.template.metadata.labels must be an object")
		}
	}
	for k, v := range ownership {
		lbls[k] = v
	}
	meta["labels"] = lbls
	meta["name"] = name
	if namespace != "" {
		meta["namespace"] = namespace
	}
	if owner != nil {
		meta["ownerReferences"] = []any{map[string]any{
			"apiVersion": owner.GetAPIVersion(), "kind": owner.GetKind(), "name": owner.GetName(),
			"uid": string(owner.GetUID()), "controller": true, "blockOwnerDeletion": true,
		}}
	}
	obj["metadata"] = meta
	return nil
}

// canOwn reports whether target can own an object in namespace ("" for a cluster-scoped object): a
// namespaced owner owns only objects of its own namespace, a cluster-scoped owner owns anything.
func canOwn(target *unstructured.Unstructured, namespace string) bool {
	return target.GetNamespace() == "" || (namespace != "" && namespace == target.GetNamespace())
}

// constGVK evaluates the apiVersion and kind of the template without variables: the controller
// watches that kind, so it cannot depend on the target.
func constGVK(ctx context.Context, e *template.Engine, tree map[string]any) (apiVersion, kind string, err error) {
	// In a fixed order: the first error is the one reported, and it must not change between runs.
	for _, f := range []struct {
		field string
		dst   *string
	}{{"apiVersion", &apiVersion}, {"kind", &kind}} {
		field, dst := f.field, f.dst
		expr, ok := tree[field].(string)
		if !ok {
			return "", "", fmt.Errorf("spec.template.%s is required: a CEL string, written 'v1' with its quotes", field)
		}
		v, err := e.Eval(ctx, expr, nil)
		if err != nil {
			return "", "", fmt.Errorf("spec.template.%s must not depend on a variable, the controller watches that kind: %w", field, err)
		}
		s, ok := v.(string)
		if !ok || s == "" {
			return "", "", fmt.Errorf("spec.template.%s: %q evaluates to %v, not a string", field, expr, v)
		}
		*dst = s
	}
	return apiVersion, kind, nil
}

// keyOf is the identity of a recorded object.
func keyOf(apiVersion, kind, namespace, name string) outKey {
	return outKey{apiVersion: apiVersion, kind: kind, namespace: namespace, name: name}
}
