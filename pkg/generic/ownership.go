package generic

import (
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

// Every object a generate object creates carries the labels the hard-coded writers put on theirs,
// plus one that tells the generate objects apart:
//
//	app.kubernetes.io/managed-by: <managed-by>   standard, informational
//	<prefix>/owner-kind:          the kind of the target (Gateway, HTTPRoute...)
//	<prefix>/owner-namespace:     the namespace of the target (labelSafe)
//	<prefix>/owner-name:          the name of the target (labelSafe)
//	<prefix>/generator:           the generate object that created it
//
// <prefix> is --annotation-prefix. The labels are what makes an object ours: listing, cleanup and
// the refusal to overwrite an object that is not ours read them, so a second instance with another
// prefix never sees, or cleans up, our objects.
const managedByLabel = "app.kubernetes.io/managed-by"

// OwnerKindLabel, OwnerNamespaceLabel, OwnerNameLabel and GeneratorLabel are the keys of the
// ownership labels under prefix.
func OwnerKindLabel(prefix string) string      { return prefix + "/owner-kind" }
func OwnerNamespaceLabel(prefix string) string { return prefix + "/owner-namespace" }
func OwnerNameLabel(prefix string) string      { return prefix + "/owner-name" }
func GeneratorLabel(prefix string) string      { return prefix + "/generator" }

// generatorID is the value of the generator label of a generate object: its kind class and name,
// which cannot collide (a namespace has no dot, and the two classes start differently).
func generatorID(kind Kind, key types.NamespacedName) string {
	if kind.Namespaced() {
		return template.LabelSafe("n-" + key.Namespace + "." + key.Name)
	}
	return template.LabelSafe("c-" + key.Name)
}

// ownerLabels are the labels of the objects generated for target.
func (r *generateReconciler) ownerLabels(target *unstructured.Unstructured) map[string]string {
	p := r.cfg.AnnotationPrefix
	return map[string]string{
		managedByLabel:         r.cfg.ManagedBy,
		OwnerKindLabel(p):      target.GetKind(),
		OwnerNamespaceLabel(p): template.LabelSafe(target.GetNamespace()),
		OwnerNameLabel(p):      template.LabelSafe(target.GetName()),
		GeneratorLabel(p):      r.genID,
	}
}

// ours reports whether an existing object found under the name a generated object would get may be
// written: it carries every ownership label of this target, the generator label of this generate
// object included. Labels can be written by anyone, so this is the line between "ours" and
// "in the way", not a proof of origin: an object without the generator label, such as one a
// hard-coded writer created, is never adopted, overwritten or deleted (it is a Conflict; see the
// migration in docs/allowlist-patch.md).
func (r *generateReconciler) ours(existing, target *unstructured.Unstructured) bool {
	have := existing.GetLabels()
	for k, want := range r.ownerLabels(target) {
		if have[k] != want {
			return false
		}
	}
	return true
}

// generated reports whether an object carries the labels this generate object put on what it
// created: only those are deleted. owner is the target the object was generated for, from the status;
// without it (a sweep by label) the owner labels must at least name a target of the kind targeted.
func (r *generateReconciler) generated(existing *unstructured.Unstructured, owner *types.NamespacedName) bool {
	have := existing.GetLabels()
	p := r.cfg.AnnotationPrefix
	if have[managedByLabel] != r.cfg.ManagedBy || have[GeneratorLabel(p)] != r.genID || have[OwnerKindLabel(p)] != r.obj.Target.Kind {
		return false
	}
	if owner == nil {
		return have[OwnerNameLabel(p)] != ""
	}
	return have[OwnerNamespaceLabel(p)] == template.LabelSafe(owner.Namespace) && have[OwnerNameLabel(p)] == template.LabelSafe(owner.Name)
}

// Source is the target of a generated object, as recorded in status.generated[].source:
// kind/namespace/name, followed by #<name of the generated object> when a foreach made several.
func sourceOf(target *unstructured.Unstructured, item string) string {
	s := target.GetKind() + "/" + target.GetNamespace() + "/" + target.GetName()
	if item != "" {
		s += "#" + item
	}
	return s
}

// targetOfSource is the namespace and name of the target a source names.
func targetOfSource(source string) types.NamespacedName {
	source, _, _ = strings.Cut(source, "#")
	parts := strings.SplitN(source, "/", 3)
	if len(parts) != 3 {
		return types.NamespacedName{}
	}
	return types.NamespacedName{Namespace: parts[1], Name: parts[2]}
}
