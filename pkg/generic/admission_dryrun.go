package generic

import (
	"context"
	"errors"
	"fmt"
	"slices"

	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

// listLimit is how many targets of the scope are read to find the ones that match: a dry-run needs a
// few, not all of them.
const listLimit = 50

// dryRun renders the object against the targets that match it now and has the API server dry-run
// the result. Everything it finds is a warning: the targets, the CIDRs and the CRDs change after
// admission, and the controller checks again at each reconcile.
//
// It runs with the controller's credentials, which the requester does not have, so it does only what
// the requester may do: the targets are read and the objects dry-run only in the scope of the object
// (its own namespace for the namespaced kinds), only of the kinds it targets or generates, and only
// once a SubjectAccessReview of the requester allows each read (get, list, and what lookup() gets)
// and write (patch, create). What is not allowed is skipped with a warning that names the missing
// permission and says nothing of the objects. Secrets are never read nor written.
func (a *admission) dryRun(ctx context.Context) {
	cfg := a.v.cfg
	if cfg.Dynamic == nil || cfg.Mapper == nil {
		return
	}
	if _, known := ctx.Value(requesterKey{}).(authenticationv1.UserInfo); !known || cfg.Authorizer == nil {
		a.warn("the dry-run is skipped: the requester of the object is not known, so what it may read and write cannot be checked")
		return
	}
	ctx, lookups := withLookup(withMemo(ctx), a.obj, nil)
	ctx = template.WithLookup(ctx, authorizedLookup{inner: lookups, a: a})

	var err error
	if a.obj.Kind.IsPatch() {
		err = a.dryRunPatch(ctx)
	} else {
		err = a.dryRunGenerate(ctx)
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		a.warn("the dry-run was stopped, the admission is limited to %s: the controller checks the objects again at each reconcile", cfg.DryRunTimeout)
	case err != nil:
		a.warn("the dry-run apply could not be made: %v", err)
	}
}

// listTargets reads the first targets of the object's own scope that its selector keeps.
func (a *admission) listTargets(ctx context.Context, t *targetSet) ([]*unstructured.Unstructured, error) {
	mapping, err := t.resolveMapping()
	if err != nil {
		return nil, fmt.Errorf("the API server serves no %s in %s: nothing to render against", a.obj.Target.Kind, a.obj.Target.GroupVersion())
	}
	list, err := t.resource(mapping, t.scopeNamespace()).List(ctx, metav1.ListOptions{LabelSelector: t.selector.String(), Limit: listLimit})
	if err != nil {
		return nil, fmt.Errorf("list the %s objects: %w", a.obj.Target.Kind, err)
	}
	var out []*unstructured.Unstructured
	for i := range list.Items {
		// A namespaced object acts only on the objects of its own namespace: a cluster-scoped kind
		// lists whatever the namespace, and none of its objects is one the controller would touch.
		if t.obj.Kind.Namespaced() && list.Items[i].GetNamespace() != t.obj.Key.Namespace {
			continue
		}
		out = append(out, &list.Items[i])
	}
	return out, nil
}

func ref(u *unstructured.Unstructured) string {
	if u.GetNamespace() == "" {
		return u.GetKind() + " " + u.GetName()
	}
	return u.GetKind() + " " + u.GetNamespace() + "/" + u.GetName()
}

func (a *admission) dryRunPatch(ctx context.Context) error {
	r := newPatchReconciler(PatchConfig{Engine: a.v.cfg.Engine, CIDRs: a.v.cfg.CIDRs}, a.obj)
	if r.setupErr != nil {
		return r.setupErr
	}
	mapping, err := r.resolveMapping()
	if err != nil {
		return fmt.Errorf("the API server serves no %s in %s: nothing to render against", a.obj.Target.Kind, a.obj.Target.GroupVersion())
	}
	if slices.Contains(neverRead, a.obj.Target.GroupKind()) {
		a.warn("dry-run of %s skipped: Secrets are never read by the dry-run", a.obj.Target.Kind)
		return nil
	}
	// Mode Update writes with update where apply writes with patch: the requester needs the verb.
	write := "patch"
	if r.updateMode() {
		write = "update"
	}
	if !a.canAll(ctx, mapping.Resource.GroupResource(), r.scopeNamespace(), "get", "list", write) {
		return nil
	}
	targets, err := a.listTargets(ctx, r.targetSet)
	if err != nil {
		return err
	}
	quiet := quietly(ctx)
	done := 0
	for _, target := range targets {
		if done >= a.v.cfg.MaxDryRunTargets {
			break
		}
		vars, err := r.vars(quiet, target)
		if err != nil {
			a.warn("%s: %v", ref(target), err)
			continue
		}
		matches, err := r.matches(quiet, target, vars)
		if err == nil && matches && a.obj.Targeting.When != "" {
			matches, err = r.evalBool(quiet, "spec.when", a.obj.Targeting.When, vars)
		}
		if err != nil {
			a.warn("%s: %v", ref(target), err)
			continue
		}
		if !matches {
			continue
		}
		done++
		rendered, err := r.render(quiet, vars)
		if _, failed := template.AsFail(err); failed {
			continue // the patch leaves this target as it is, on purpose
		}
		if err != nil {
			a.warn("rendering for %s: %v", ref(target), err)
			continue
		}
		if r.updateMode() {
			a.dryRunUpdate(ctx, r, mapping, target, rendered, vars)
			if err := ctx.Err(); err != nil {
				return err
			}
			continue
		}
		if _, err := r.applyWith(ctx, mapping, target, rendered, []string{metav1.DryRunAll}); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			a.warn("dry-run apply to %s: %s", ref(target), apiMessage(err))
		}
	}
	if done == 0 {
		a.warn("no %s matches yet: the patch is checked against the schema only, the controller checks it against each match", a.obj.Target.Kind)
	}
	return nil
}

// dryRunUpdate is the dry-run of a patch in mode Update on one target: the patch is merged into the
// target and updated with dryRun All, and spec.revert is rendered against it, so that an expression
// that fails at the time it takes the patch back is reported now.
func (a *admission) dryRunUpdate(ctx context.Context, r *patchReconciler, m *apimeta.RESTMapping, target *unstructured.Unstructured, rendered map[string]any, vars template.Vars) {
	if _, err := r.updateWith(ctx, m, target, rendered, []string{metav1.DryRunAll}); err != nil {
		if ctx.Err() == nil {
			a.warn("dry-run update of %s: %s", ref(target), apiMessage(err))
		}
		return
	}
	if r.revertTree == nil {
		return
	}
	merged := &unstructured.Unstructured{Object: template.Merge(target.Object, rendered)}
	revertVars := template.Vars{template.VarSelf: merged.Object, template.VarCIDRs: vars[template.VarCIDRs]}
	back, err := r.renderRevert(quietly(ctx), revertVars)
	if err != nil {
		a.warn("rendering spec.revert for %s: %v", ref(target), err)
		return
	}
	if _, err := r.updateWith(ctx, m, merged, back, []string{metav1.DryRunAll}); err != nil && ctx.Err() == nil {
		a.warn("dry-run update of %s with spec.revert: %s", ref(target), apiMessage(err))
	}
}

func (a *admission) dryRunGenerate(ctx context.Context) error {
	r := newGenerateReconciler(GenerateConfig{
		Engine: a.v.cfg.Engine, CIDRs: a.v.cfg.CIDRs, AnnotationPrefix: a.v.cfg.AnnotationPrefix, ManagedBy: a.v.cfg.ManagedBy,
	}, a.obj)
	if r.setupErr != nil {
		return r.setupErr
	}
	out, err := r.resolveOutMapping()
	if err != nil {
		return fmt.Errorf("%v: nothing to dry-run", err)
	}
	if slices.Contains(neverRead, a.obj.Target.GroupKind()) || slices.Contains(neverRead, r.outGVK.GroupKind()) {
		a.warn("dry-run skipped: Secrets are never read nor written by the dry-run")
		return nil
	}
	targetMapping, err := r.resolveMapping()
	if err != nil {
		return fmt.Errorf("the API server serves no %s in %s: nothing to render against", a.obj.Target.Kind, a.obj.Target.GroupVersion())
	}
	if !a.canAll(ctx, targetMapping.Resource.GroupResource(), r.scopeNamespace(), "get", "list") {
		return nil
	}
	targets, err := a.listTargets(ctx, r.targetSet)
	if err != nil {
		return err
	}
	quiet := quietly(ctx)
	done := 0
	for _, target := range targets {
		if done >= a.v.cfg.MaxDryRunTargets {
			break
		}
		vars, err := r.vars(quiet, target)
		if err != nil {
			a.warn("%s: %v", ref(target), err)
			continue
		}
		holds, err := r.holds(quiet, target, vars)
		if err != nil {
			a.warn("%s: %v", ref(target), err)
			continue
		}
		if !holds {
			continue
		}
		done++
		objs, err := r.render(quiet, target, vars)
		if _, failed := template.AsFail(err); failed {
			continue // the generate object leaves this target alone, on purpose
		}
		if err != nil {
			a.warn("rendering for %s: %v", ref(target), err)
			continue
		}
		for _, o := range objs {
			if !a.canAll(ctx, out.Resource.GroupResource(), o.key.namespace, "create", "patch") {
				continue // only this one is refused: the next may be in a namespace the requester can write
			}
			body := &unstructured.Unstructured{Object: runtimeCopy(o.obj)}
			_, err := resourceOf(a.v.cfg.Dynamic, out, o.key.namespace).Apply(ctx, o.key.name, body,
				metav1.ApplyOptions{FieldManager: r.manager, Force: true, DryRun: []string{metav1.DryRunAll}})
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				a.warn("dry-run apply of %s generated for %s: %s", o.key, ref(target), apiMessage(err))
			}
		}
	}
	if done == 0 {
		a.warn("no %s matches yet: the template is checked against the schema only, the controller checks it against each match", a.obj.Target.Kind)
	}
	return nil
}

// apiMessage is what the API server said, without the wrapping of the client.
func apiMessage(err error) string {
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		return status.Status().Message
	}
	return err.Error()
}
