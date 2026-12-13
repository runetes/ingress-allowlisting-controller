package generic

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	dcrreconcile "github.com/runetes/dynamic-controller-runtime/pkg/reconcile"
	corev1 "k8s.io/api/core/v1"

	log "github.com/runetes/go-log-toolkit"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

// Grouping (spec.groupBy). The targets that evaluate groupBy to the same key are generated together:
// one object per key, rendered from all its members (.group, ordered by namespace and name, and
// .groupKey). groupBy gives a string, or a list of strings for a target that belongs to several
// groups (an HTTPRoute attached to two Gateways); empty means in no group: the target is generated
// alone, as a group of itself with an empty key.
//
// The dcr controller reconciles one target at a time, so a reconcile lists the targets of the object
// (one List, scoped to its own namespace for the namespaced kinds), takes the groups of each, and
// renders the groups of the target again: the ones it is in, and the ones it was in at the last sync
// (it left them), which lose it. A group with no member left has its object deleted. A group is
// rendered from all its members whichever of them is reconciled, in the same canonical order, so the
// members agree on the object (and its hash) and the ones after the first write nothing.

// grouped is true for an object that has groupBy.
func (r *generateReconciler) grouped() bool { return r.obj.Generate.GroupBy != "" }

func groupOwner(key string) types.NamespacedName {
	return types.NamespacedName{Namespace: GroupOwnerNamespace, Name: key}
}

func (o output) describe() string {
	if o.group != "" {
		return "group " + o.group
	}
	return o.source
}

// ReasonInvalidGroupKey is the reason of the Warning Event of a target whose groupBy gave no usable
// key: the target is generated alone. The hard-coded writer uses the same reason for its merge key.
const ReasonInvalidGroupKey = "InvalidMergeKey"

// groupKeys evaluates groupBy for one target: its group keys, sorted and without duplicates, none
// when it is generated alone. problems says what was wrong with the value: an expression that fails,
// a value that is not a string or a list of strings, an empty or non-string item in a list. A value
// that is wrong as a whole gives no key, a list keeps its usable items. A wrong value is not an
// error: the target is still generated, alone. err is only the end of the controller.
func (r *generateReconciler) groupKeys(ctx context.Context, vars template.Vars) (keys, problems []string, err error) {
	v, err := r.cfg.Engine.Eval(ctx, r.obj.Generate.GroupBy, vars)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, nil, cerr // the controller is stopping: not the target's fault
		}
		return nil, []string{fmt.Sprintf("spec.groupBy: %v", err)}, nil
	}
	switch x := v.(type) {
	case nil:
		problems = []string{"spec.groupBy: evaluates to null, not a key"}
	case string:
		if x == "" {
			problems = []string{"spec.groupBy: evaluates to an empty key"}
		}
		keys = []string{x}
	case []any:
		for i, e := range x {
			s, ok := e.(string)
			switch {
			case !ok:
				problems = append(problems, fmt.Sprintf("spec.groupBy: item %d is a %T, not a string", i, e))
			case s == "":
				problems = append(problems, fmt.Sprintf("spec.groupBy: item %d is an empty key", i))
			default:
				keys = append(keys, s)
			}
		}
	default:
		return nil, []string{fmt.Sprintf("spec.groupBy: %q evaluates to a %T, not a string or a list of strings", r.obj.Generate.GroupBy, v)}, nil
	}
	keys = slices.DeleteFunc(keys, func(k string) bool { return k == "" })
	slices.Sort(keys)
	return slices.Compact(keys), problems, nil
}

// ownKeys is groupKeys for the target being reconciled: what is wrong with its key, and what groupBy
// reports with warn() (an invalid merge key), is a Warning Event on the target with the reason
// InvalidMergeKey, once until it changes. The target is generated alone when it has no usable key.
func (r *generateReconciler) ownKeys(ctx context.Context, key types.NamespacedName, target *unstructured.Unstructured, vars template.Vars) ([]string, error) {
	type warning struct{ reason, message string }
	var warnings []warning
	ctx = template.WithWarnings(ctx, func(reason, message string) { warnings = append(warnings, warning{reason, message}) })
	keys, problems, err := r.groupKeys(ctx, vars)
	if err != nil {
		return nil, err
	}
	for _, p := range problems {
		warnings = append(warnings, warning{ReasonInvalidGroupKey, p + ": ignored, the target is generated alone until it is fixed"})
	}
	said := make([]string, len(warnings))
	for i, w := range warnings {
		said[i] = w.reason + "\x00" + w.message
	}
	signature := strings.Join(said, "\n")
	r.mu.Lock()
	changed := r.keyWarned[key] != signature
	if signature == "" {
		delete(r.keyWarned, key)
	} else {
		r.keyWarned[key] = signature
	}
	r.mu.Unlock()
	if changed {
		for _, w := range warnings {
			recordEvent(r.obj.Deps.Events, target, corev1.EventTypeWarning, w.reason, "ReadGroupKey", w.message)
			log.DefaultLogger.WithContext(ctx).Warnf("%s %s: %s %s/%s: %s: %s", r.obj.Kind, r.obj.Key, target.GetKind(), target.GetNamespace(), target.GetName(), w.reason, w.message)
		}
	}
	return keys, nil
}

// reconcileGrouped brings the objects of the groups of one matching target, and the ones it has of
// its own, to the state the generate object describes.
func (r *generateReconciler) reconcileGrouped(ctx context.Context, key types.NamespacedName, target *unstructured.Unstructured, vars template.Vars) (dcrreconcile.Result, error) {
	keys, err := r.ownKeys(ctx, key, target, vars)
	if err != nil {
		return r.reject(ctx, key, err)
	}
	if len(keys) == 0 {
		// Alone: it renders as a group of itself, then leaves the groups it was in.
		objs, err := r.render(ctx, target, vars)
		if failed, ok := template.AsFail(err); ok {
			r.warn(target, failed.Reason, "RenderTemplate", failed.Message)
			return dcrreconcile.Result{}, r.settle(ctx, key, nil)
		}
		if err != nil {
			return r.reject(ctx, key, err)
		}
		r.clearWarned(key)
		res, err := r.sync(ctx, key, target, objs)
		if err != nil {
			return res, err
		}
		if !r.ownObjectsInPlace(key, objs) {
			// Its own object is refused or rejected: the groups it was in are all it has. It stays a
			// member of them, for the other members too, until its own object is written.
			held := r.groupsHolding(key)
			if len(held) == 0 {
				return res, nil
			}
			_, err := r.syncGroups(ctx, key, target, held)
			return res, err
		}
		_, err = r.syncGroups(ctx, key, nil, nil)
		return res, errors.Join(err, r.settle(ctx, key, r.keepInvalid(key)))
	}

	res, err := r.syncGroups(ctx, key, target, keys)
	if err != nil {
		return dcrreconcile.Result{}, errors.Join(err, r.settle(ctx, key, nil))
	}
	if res.invalid != "" {
		log.DefaultLogger.WithContext(ctx).Warnf("%s %s: %s", r.obj.Kind, r.obj.Key, res.invalid)
		return dcrreconcile.Result{RequeueAfter: r.retry}, r.settle(ctx, key, func() { r.invalid[key] = res.invalid })
	}
	// What it had of its own before it joined its groups goes once they are written, and stays
	// where one is refused: it is all the target has there.
	var errs []error
	if res.clean {
		errs = append(errs, r.removeOutputs(ctx, key, nil))
	}
	errs = append(errs, r.settle(ctx, key, nil))
	return dcrreconcile.Result{}, errors.Join(errs...)
}

// groupsHolding are the groups the target was a member of at the last sync. After a restart they are
// the ones Start found, so a target that was alone when the controller came up has none: the hold of
// its groups starts with the next change of its key.
func (r *generateReconciler) groupsHolding(key types.NamespacedName) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var held []string
	for k, ms := range r.members {
		if slices.Contains(ms, key) {
			held = append(held, k)
		}
	}
	return held
}

// mergeKeys is the sorted union of two lists of keys.
func mergeKeys(a, b []string) []string {
	out := append(slices.Clone(a), b...)
	slices.Sort(out)
	return slices.Compact(out)
}

// ownObjectsInPlace is true when every object the target rendered for itself is written, and the
// target is not invalid: none was refused (a Conflict entry) or rejected by the API server.
func (r *generateReconciler) ownObjectsInPlace(key types.NamespacedName, objs rendered) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, invalid := r.invalid[key]; invalid {
		return false
	}
	for _, o := range objs {
		if e, ok := r.tracked[o.key]; !ok || e.State != ipamv1alpha1.TrackedObjectApplied {
			return false
		}
	}
	return true
}

// keepInvalid is the change that leaves the target as invalid when sync found it so.
func (r *generateReconciler) keepInvalid(key types.NamespacedName) func() {
	r.mu.Lock()
	msg, invalid := r.invalid[key]
	r.mu.Unlock()
	if !invalid {
		return nil
	}
	return func() { r.invalid[key] = msg }
}

// groupResult is what syncing the groups of a target found.
type groupResult struct {
	// clean is true when every group that has members was written or already in place: nothing was
	// refused or rejected, so the objects a group replaces can go.
	clean bool
	// invalid is the message of the first group the API server rejected or whose template failed.
	invalid string
}

// syncGroups renders again the groups of the target: the ones it is in now (keys, with the target,
// nil when it is not a member of any), the ones it was in, and the ones recorded for which no member
// is left. A group with members is written when it differs; a group without members, or for which
// the template has no object, has its object deleted, after the others are written and only when
// they all were.
func (r *generateReconciler) syncGroups(ctx context.Context, self types.NamespacedName, target *unstructured.Unstructured, keys []string) (groupResult, error) {
	r.groupMu.Lock()
	defer r.groupMu.Unlock()

	snap, err := r.snapshot(ctx, self, target, keys)
	if err != nil {
		return groupResult{}, err
	}
	mapping, err := r.resolveOutMapping()
	if err != nil {
		return groupResult{}, err
	}
	res := groupResult{clean: true}
	var errs []error
	var gone []string // groups with no object to write
	rendered := map[string]outKey{}
	for _, k := range r.affectedGroups(self, keys, snap) {
		members := snap[k]
		if len(members) == 0 {
			gone = append(gone, k)
			continue
		}
		o, err := r.renderGroup(ctx, k, members)
		if cerr := ctx.Err(); cerr != nil {
			return groupResult{}, cerr // the controller is stopping: not the group's fault
		}
		if failed, ok := template.AsFail(err); ok {
			regarding := regardingOf(target, members)
			r.warn(regarding, failed.Reason, "RenderTemplate", failed.Message)
			res.clean = false
			continue
		}
		if err != nil {
			res.clean, res.invalid = false, firstOf(res.invalid, fmt.Sprintf("group %s: %v", k, err))
			continue
		}
		if o == nil {
			gone = append(gone, k)
			continue
		}
		if err := r.ensure(ctx, mapping, regardingOf(target, members), *o); err != nil {
			res.clean = false
			if isRejected(err) {
				res.invalid = firstOf(res.invalid, fmt.Sprintf("group %s: %s: %v", k, o.key, err))
				continue
			}
			errs = append(errs, err)
			continue
		}
		if r.isRefused(o.key) {
			res.clean = false
			continue
		}
		rendered[k] = o.key
	}

	// Deletions wait for every group to be written: the objects of a group a target left, and the
	// ones a group no longer renders (its name changed), are what allows its members until the
	// group they joined, or the new object, is in place.
	if res.clean {
		for k, ok := range rendered {
			if err := r.removeOutputs(ctx, groupOwner(k), map[outKey]struct{}{ok: {}}); err != nil {
				errs = append(errs, err)
			}
		}
		for _, k := range gone {
			if err := r.removeOutputs(ctx, groupOwner(k), nil); err != nil {
				errs = append(errs, err)
			}
		}
	}

	r.mutate(func() {
		r.members = make(map[string][]types.NamespacedName, len(snap))
		for k, ms := range snap {
			r.members[k] = memberNames(ms)
		}
	})
	return res, errors.Join(errs...)
}

func firstOf(first, next string) string {
	if first != "" {
		return first
	}
	return next
}

// isRejected is true for an error that retrying cannot fix: the API server refuses the object.
func isRejected(err error) bool {
	return apierrors.IsInvalid(err) || apierrors.IsBadRequest(err)
}

// isRefused is true when the last write of the object was refused: it exists and is not ours.
func (r *generateReconciler) isRefused(k outKey) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.tracked[k]
	return ok && e.State == ipamv1alpha1.TrackedObjectConflict
}

// regardingOf is what the Event about a group is about: the target when it is a member, else the
// first member.
func regardingOf(target *unstructured.Unstructured, members []*unstructured.Unstructured) *unstructured.Unstructured {
	if target != nil {
		for _, m := range members {
			if m.GetNamespace() == target.GetNamespace() && m.GetName() == target.GetName() {
				return target
			}
		}
	}
	return members[0]
}

func memberNames(ms []*unstructured.Unstructured) []types.NamespacedName {
	out := make([]types.NamespacedName, len(ms))
	for i, m := range ms {
		out[i] = types.NamespacedName{Namespace: m.GetNamespace(), Name: m.GetName()}
	}
	return out
}

// affectedGroups are the groups to render again for a reconcile of self: its groups, the ones it was
// in at the last sync, and the recorded ones that have no member any more (a restart or a lost
// event cannot leave their object in place).
func (r *generateReconciler) affectedGroups(self types.NamespacedName, keys []string, snap map[string][]*unstructured.Unstructured) []string {
	set := map[string]struct{}{}
	for _, k := range keys {
		set[k] = struct{}{}
	}
	r.mu.Lock()
	for k, ms := range r.members {
		if slices.Contains(ms, self) {
			set[k] = struct{}{}
		}
	}
	for _, e := range r.tracked {
		if e.Group != "" && len(snap[e.Group]) == 0 {
			set[e.Group] = struct{}{}
		}
	}
	r.mu.Unlock()
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// snapshot is the members of every group, from one List of the targets of the object: the ones that
// are selected, match, satisfy `when` and have a group key, each group ordered by namespace and name.
// self is the target being reconciled, read just now: it replaces its entry of the List, and is not
// a member (target nil) when it is not in a group. The others are evaluated silently (no Event, no
// metric): they are reported when they are reconciled themselves. One that cannot be evaluated is
// left out; its own reconcile reports it.
//
// A namespaced object groups the targets of its own namespace only: the List is scoped to it, and a
// target of another namespace is dropped whatever the List returned.
func (r *generateReconciler) snapshot(ctx context.Context, self types.NamespacedName, target *unstructured.Unstructured, keys []string) (map[string][]*unstructured.Unstructured, error) {
	mapping, err := r.resolveMapping()
	if err != nil {
		return nil, err
	}
	list, err := r.resource(mapping, r.scopeNamespace()).List(ctx, metav1.ListOptions{LabelSelector: r.selector.String()})
	if err != nil {
		return nil, fmt.Errorf("list the targets to group: %w", err)
	}
	quiet := quietly(ctx)
	groups := map[string][]*unstructured.Unstructured{}
	for i := range list.Items {
		x := &list.Items[i]
		if (types.NamespacedName{Namespace: x.GetNamespace(), Name: x.GetName()}) == self || x.GetDeletionTimestamp() != nil || !r.mayGroup(x) {
			continue
		}
		// A target that no longer gives a group, or that cannot be evaluated, is taken out of the groups
		// it was in by its own reconcile, not by the one of another member: that one cannot know
		// whether the target's own objects are written, and the group is what allows it until they are.
		var ks []string
		if vars, err := r.vars(quiet, x); err == nil {
			if holds, err := r.holds(quiet, x, vars); err == nil && holds {
				ks, _, _ = r.groupKeys(quiet, vars) // its own reconcile reports the problems
			}
		}
		for _, k := range mergeKeys(ks, r.groupsHolding(types.NamespacedName{Namespace: x.GetNamespace(), Name: x.GetName()})) {
			groups[k] = append(groups[k], x)
		}
	}
	if target != nil && r.mayGroup(target) {
		for _, k := range keys {
			groups[k] = append(groups[k], target)
		}
	}
	for _, ms := range groups {
		sort.Slice(ms, func(i, j int) bool {
			if ms[i].GetNamespace() != ms[j].GetNamespace() {
				return ms[i].GetNamespace() < ms[j].GetNamespace()
			}
			return ms[i].GetName() < ms[j].GetName()
		})
	}
	return groups, nil
}

// mayGroup is false for a target a namespaced object must not group: one of another namespace.
func (r *generateReconciler) mayGroup(x *unstructured.Unstructured) bool {
	return !r.obj.Kind.Namespaced() || x.GetNamespace() == r.obj.Key.Namespace
}

// renderGroup renders the object of one group from its members, nil when the template has no object
// for it (its name evaluates to nothing).
func (r *generateReconciler) renderGroup(ctx context.Context, key string, members []*unstructured.Unstructured) (*output, error) {
	objects := make([]any, len(members))
	for i, m := range members {
		objects[i] = m.Object
	}
	vars := template.Vars{template.VarGroup: objects, template.VarGroupKey: key}
	// The members other than the reconciled target are not reported: quietly.
	ctx = quietly(ctx)
	name, err := r.evalString(ctx, "spec.name", r.obj.Generate.Name, vars)
	if err != nil {
		return nil, err
	}
	if name == "" {
		return nil, nil
	}
	mapping, err := r.resolveOutMapping()
	if err != nil {
		return nil, err
	}
	namespace := ""
	if mapping.Scope.Name() == apimeta.RESTScopeNameNamespace {
		switch {
		case r.obj.Kind.Namespaced():
			namespace = r.obj.Key.Namespace
		case r.obj.Generate.Namespace == "":
			return nil, fmt.Errorf("spec.namespace is required with groupBy: a group has no namespace of its own")
		default:
			if namespace, err = r.evalString(ctx, "spec.namespace", r.obj.Generate.Namespace, vars); err != nil {
				return nil, err
			}
			if namespace == "" {
				return nil, fmt.Errorf("spec.namespace: %q evaluates to an empty namespace", r.obj.Generate.Namespace)
			}
		}
	} else if r.obj.Kind.Namespaced() {
		return nil, fmt.Errorf("%s writes in its own namespace and %s is cluster-scoped: use a ClusterAllowListGenerate", r.obj.Kind, r.outGVK.Kind)
	}
	tree, err := r.cfg.Engine.Render(ctx, r.tree, vars)
	if err != nil {
		if _, failed := template.AsFail(err); failed {
			return nil, err
		}
		return nil, fmt.Errorf("spec.template.%w", err)
	}
	obj, ok := tree.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("spec.template must render to an object")
	}
	labels := r.groupLabels(key)
	if err := r.shape(obj, name, namespace, labels, nil); err != nil {
		return nil, err
	}
	hash, err := template.Hash(obj)
	if err != nil {
		return nil, err
	}
	return &output{
		key:    outKey{apiVersion: r.outGVK.GroupVersion().String(), kind: r.outGVK.Kind, namespace: namespace, name: name},
		group:  key,
		labels: labels,
		obj:    obj,
		hash:   hash,
	}, nil
}

// startGroups is the part of Start that concerns groups. It takes up the members of the groups, which
// the status does not record, so that the first reconciles after a restart know who is in what and
// the status counts the same targets as before, and it deletes the objects recorded for a group that
// has no member, or that this object does not have any more (groupBy was removed from the spec):
// their targets may be gone, or changed, while the controller was down, and no reconcile of a target
// would find them.
func (r *generateReconciler) startGroups(ctx context.Context) error {
	r.mu.Lock()
	has := false
	for _, e := range r.tracked {
		has = has || e.Group != ""
	}
	r.mu.Unlock()
	if !has && !r.grouped() {
		return nil
	}
	r.groupMu.Lock()
	defer r.groupMu.Unlock()
	var snap map[string][]*unstructured.Unstructured
	if r.grouped() {
		var err error
		if snap, err = r.snapshot(ctx, types.NamespacedName{}, nil, nil); err != nil {
			return err
		}
		r.mutate(func() {
			r.members = make(map[string][]types.NamespacedName, len(snap))
			for k, ms := range snap {
				r.members[k] = memberNames(ms)
				for _, m := range memberNames(ms) {
					r.matched[m] = struct{}{}
				}
			}
		})
	}
	r.mu.Lock()
	var stale []string
	for _, e := range r.tracked {
		if e.Group != "" && len(snap[e.Group]) == 0 && !slices.Contains(stale, e.Group) {
			stale = append(stale, e.Group)
		}
	}
	r.mu.Unlock()
	sort.Strings(stale)
	var errs []error
	for _, k := range stale {
		errs = append(errs, r.removeOutputs(ctx, groupOwner(k), nil))
	}
	return errors.Join(errs...)
}
