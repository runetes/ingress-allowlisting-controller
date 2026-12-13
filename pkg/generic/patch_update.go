package generic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	dcrreconcile "github.com/runetes/dynamic-controller-runtime/pkg/reconcile"
	log "github.com/runetes/go-log-toolkit"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

// The Update mode of a patch object (spec.mode: Update) is for what server-side apply cannot own and
// give back: an element of a list that is atomic in the schema, such as the rules of an HTTPRoute,
// which the route's author owns as a whole. The controller reads the target, merges the rendered
// patch into it like a JSON merge patch (template.Merge), and writes it with the resourceVersion it
// read: when the target changed meanwhile the API server refuses, and the patch is rendered again
// from the new target, so another writer's change is never written back over. The patch is
// rendered from the target as it is, so it must leave a target that already holds it unchanged:
// that is how an unchanged render writes nothing.
//
// There is no ownership: a field another manager wrote is overwritten when the patch sets it, and
// what the patch added is found again by spec.revert, which the user writes, not by the managedFields.

// errTargetDeleting says a target is being deleted: it is not written, as with mode Apply.
var errTargetDeleting = errors.New("the target is being deleted")

// updateAttempts is how many times a write is rendered and tried again on a conflict, before the
// reconcile fails and is retried with backoff.
const updateAttempts = 5

// updateMode is true for a patch object that writes with Update instead of apply.
func (r *patchReconciler) updateMode() bool {
	return r.obj.Patch.Mode == ipamv1alpha1.PatchModeUpdate
}

// parseRevert reads spec.revert, which mode Update with onRemoval: Revert requires.
func (r *patchReconciler) parseRevert() {
	p := r.obj.Patch
	if p.Revert != nil {
		if err := json.Unmarshal(p.Revert.Raw, &r.revertTree); err != nil || r.revertTree == nil {
			r.setupErr = fmt.Errorf("spec.revert must be an object: %v", err)
		}
	}
	if r.updateMode() && p.OnRemoval == ipamv1alpha1.OnRemovalRevert && r.revertTree == nil && r.setupErr == nil {
		r.setupErr = errors.New("spec.revert is required by mode Update with onRemoval Revert: it says what to take back")
	}
}

// updateTarget is the Update mode's write of the rendered patch of one target. It renders again
// from the target read again when the API server says the target changed meanwhile. It returns the
// object as it is after the write (or as it was read when it already held the patch), what was
// rendered last and whether anything was written.
func (r *patchReconciler) updateTarget(ctx context.Context, m *apimeta.RESTMapping, target *unstructured.Unstructured, rendered map[string]any) (*unstructured.Unstructured, map[string]any, bool, error) {
	for attempt := 1; ; attempt++ {
		if target.GetDeletionTimestamp() != nil {
			return nil, rendered, false, errTargetDeleting // it may have started to go since the read
		}
		if contains(target.Object, rendered) {
			return target, rendered, false, nil
		}
		out, err := r.updateWith(ctx, m, target, rendered, nil)
		if !apierrors.IsConflict(err) || attempt == updateAttempts {
			return out, rendered, err == nil, err
		}
		if target, rendered, err = r.rerender(ctx, m, target); err != nil {
			return nil, nil, false, err
		}
	}
}

// rerender reads the target again and renders the patch from it.
func (r *patchReconciler) rerender(ctx context.Context, m *apimeta.RESTMapping, target *unstructured.Unstructured) (*unstructured.Unstructured, map[string]any, error) {
	fresh, err := r.resource(m, target.GetNamespace()).Get(ctx, target.GetName(), metav1.GetOptions{})
	if err != nil {
		return nil, nil, err
	}
	vars, err := r.vars(quietly(ctx), fresh)
	if err != nil {
		return nil, nil, err
	}
	rendered, err := r.render(ctx, vars)
	if err != nil {
		return nil, nil, err
	}
	return fresh, rendered, nil
}

// updateWith merges rendered into target and updates it, at the resourceVersion target was read at.
// dryRun is the dry-run mode of the request ("All" validates and changes nothing; nil writes).
func (r *patchReconciler) updateWith(ctx context.Context, m *apimeta.RESTMapping, target *unstructured.Unstructured, rendered map[string]any, dryRun []string) (*unstructured.Unstructured, error) {
	if meta, has := rendered["metadata"]; has {
		if _, isMap := meta.(map[string]any); !isMap {
			return nil, apierrors.NewBadRequest("spec.patch.metadata must be an object")
		}
	}
	body := &unstructured.Unstructured{Object: template.Merge(target.Object, rendered)}
	// The managed fields are the API server's: sent back, they would be taken as the writer's own.
	unstructured.RemoveNestedField(body.Object, "metadata", "managedFields")
	setIdentity(body, target)
	body.SetResourceVersion(target.GetResourceVersion())
	return r.resource(m, target.GetNamespace()).Update(ctx, body, metav1.UpdateOptions{FieldManager: r.manager, DryRun: dryRun})
}

// reconcileUpdate writes the rendered patch of a target in Update mode, and records the result.
func (r *patchReconciler) reconcileUpdate(ctx context.Context, m *apimeta.RESTMapping, key types.NamespacedName,
	target *unstructured.Unstructured, rendered map[string]any, hash string, entry ipamv1alpha1.PatchedObject, known bool) (dcrreconcile.Result, error) {
	out, rendered, wrote, err := r.updateTarget(ctx, m, target, rendered)
	switch {
	case errors.Is(err, errTargetDeleting):
		return dcrreconcile.Result{}, nil // being deleted: not written
	case apierrors.IsNotFound(err):
		return dcrreconcile.Result{}, r.gone(ctx, key)
	case apierrors.IsInvalid(err) || apierrors.IsBadRequest(err):
		return r.reject(ctx, key, err)
	case err != nil:
		if _, failed := template.AsFail(err); failed {
			return dcrreconcile.Result{}, r.settle(ctx, key, nil)
		}
		return dcrreconcile.Result{}, fmt.Errorf("update %s %s: %w", r.obj.Kind, r.obj.Key, err)
	}
	if wrote {
		r.setWritten(key, out.GetResourceVersion())
		log.DefaultLogger.WithContext(ctx).Infof("%s %s: patched %s %s/%s", r.obj.Kind, r.obj.Key, out.GetKind(), out.GetNamespace(), out.GetName())
	}
	r.clearWarned(key)
	if h, herr := template.Hash(rendered); herr == nil {
		hash = h // the render of the last attempt is what the target holds
	}
	return dcrreconcile.Result{}, r.settle(ctx, key, func() {
		e := r.entryFor(out, entry, known)
		e.State, e.Hash = ipamv1alpha1.TrackedObjectApplied, hash
		if wrote {
			e.LastApplied = now()
		}
		r.tracked[key] = e
	})
}

// revertByUpdate takes back what the patch added to one target: spec.revert is rendered from the
// target as it is, merged into it and written like the patch, again on a conflict. A target that
// does not hold what the patch added is not written.
func (r *patchReconciler) revertByUpdate(ctx context.Context, m *apimeta.RESTMapping, ns, name string) (*unstructured.Unstructured, error) {
	if r.revertTree == nil {
		return nil, errors.New("spec.revert is required by mode Update with onRemoval Revert")
	}
	for attempt := 1; ; attempt++ {
		target, err := r.resource(m, ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		if target.GetDeletionTimestamp() != nil {
			return nil, errTargetDeleting
		}
		vars, err := r.vars(quietly(ctx), target)
		if err != nil {
			return nil, err
		}
		rendered, err := r.renderRevert(ctx, vars)
		if err != nil {
			return nil, err
		}
		if contains(target.Object, rendered) {
			return target, nil
		}
		out, err := r.updateWith(ctx, m, target, rendered, nil)
		if !apierrors.IsConflict(err) || attempt == updateAttempts {
			return out, err
		}
	}
}

// renderRevert evaluates spec.revert like spec.patch.
func (r *patchReconciler) renderRevert(ctx context.Context, vars template.Vars) (map[string]any, error) {
	out, err := r.cfg.Engine.Render(ctx, r.revertTree, vars)
	if err != nil {
		return nil, fmt.Errorf("spec.revert.%w", err)
	}
	m, ok := out.(map[string]any)
	if !ok {
		return nil, errors.New("spec.revert must render to an object")
	}
	return m, nil
}
