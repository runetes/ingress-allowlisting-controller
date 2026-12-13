package generic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	dcrbuilder "github.com/runetes/dynamic-controller-runtime/pkg/builder"
	dcrclient "github.com/runetes/dynamic-controller-runtime/pkg/client"
	dcrevent "github.com/runetes/dynamic-controller-runtime/pkg/event"
	dcrhandler "github.com/runetes/dynamic-controller-runtime/pkg/handler"
	dcrpredicate "github.com/runetes/dynamic-controller-runtime/pkg/predicate"
	dcrreconcile "github.com/runetes/dynamic-controller-runtime/pkg/reconcile"
	log "github.com/runetes/go-log-toolkit"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

// ReasonPolicyConflict is the reason of the Warning Event of a generate controller that refuses to
// overwrite an existing object that is not its own. The hard-coded writers use the same reason.
const ReasonPolicyConflict = "AllowlistPolicyConflict"

// GenerateConfig configures the generate controllers.
type GenerateConfig struct {
	// Engine evaluates the expressions of the objects.
	Engine *template.Engine
	// CIDRs resolves the groups a target names. It must be the Resolver of Engine.
	CIDRs CIDRSource
	// AnnotationPrefix is the prefix of the ownership labels (--annotation-prefix).
	AnnotationPrefix string
	// ManagedBy is the value of the app.kubernetes.io/managed-by label.
	ManagedBy string
	// MaxTracked caps status.generated; MaxTrackedObjects when zero.
	MaxTracked int
	// InvalidRetry is DefaultInvalidRetry when zero.
	InvalidRetry time.Duration
	// Lookups caches the namespaces lookup() reads; nil reads them every time.
	Lookups *LookupCache
}

// NewGenerateFactory returns the Factory of the AllowListGenerate and ClusterAllowListGenerate kinds.
//
// The reconciler of an object receives the name of one target. It reads the target (a Get per
// reconcile: dcr is metadata-only), decides whether it matches (label selector, `match`, `when`),
// renders one object per target, or per item of `foreach`, and applies each server-side under the
// field manager allowlist-patch/<namespace>.<name>. An object that exists without the ownership
// labels of the target is not written: it is refused and reported (Warning Event
// AllowlistPolicyConflict, Conflict condition). A rendered object that was written before, and
// is not rendered any more (the target stopped matching, a rule went), is deleted.
//
// An unchanged render writes nothing: no apply, no status update, no Event. The reconciler records
// every object it generated in status.generated, which Cleanup and the next controller read.
func NewGenerateFactory(cfg GenerateConfig) Factory {
	return func(obj Object, b *dcrbuilder.Builder) (dcrreconcile.Reconciler, error) {
		if obj.Generate == nil {
			return nil, fmt.Errorf("generic: %s %s is not a generate object", obj.Kind, obj.Key)
		}
		r := newGenerateReconciler(cfg, obj)
		if err := r.watch(b); err != nil {
			return nil, err
		}
		return r, nil
	}
}

// generateReconciler reconciles the targets of one AllowListGenerate or ClusterAllowListGenerate.
type generateReconciler struct {
	*targetSet
	cfg     GenerateConfig
	obj     Object
	manager string
	genID   string
	max     int
	retry   time.Duration

	// Configuration errors found when the snapshot was taken, reported as Invalid at each reconcile.
	tree     map[string]any
	outGVK   schema.GroupVersionKind
	setupErr error

	outMu      sync.Mutex
	outMapping *apimeta.RESTMapping

	// groupMu serialises the group part of the reconciles (groupBy): a group is rendered from every
	// member, so two members reconciled at once must not write, or delete, one after a snapshot that
	// the other has made stale.
	groupMu sync.Mutex

	// mu guards the state below; it is held while the status is written, so concurrent targets
	// write one after the other, each the latest state.
	mu        sync.Mutex
	tracked   map[outKey]ipamv1alpha1.GeneratedObject
	matched   map[types.NamespacedName]struct{}
	invalid   map[types.NamespacedName]string
	warned    map[types.NamespacedName]string // the last Warning Event of each target, to record a repeat once
	truncated bool
	status    ipamv1alpha1.AllowListGenerateStatus // what the API holds, as far as this reconciler knows
	// members are the members of each group at its last sync, in order: they tell which group a
	// target that stopped matching has to be taken out of, and who to reconcile when the object of a
	// group changes. After a restart they are known again once the targets have been reconciled.
	members map[string][]types.NamespacedName
	// keyWarned is what each target was last told about its group key (InvalidMergeKey...), so that
	// a warning is one Event until it changes, not one per reconcile.
	keyWarned map[types.NamespacedName]string

	// written holds the resourceVersion each object had after this reconciler's last apply, so the
	// watch ignores its own writes.
	wmu     sync.RWMutex
	written map[outKey]string
}

func newGenerateReconciler(cfg GenerateConfig, obj Object) *generateReconciler {
	r := &generateReconciler{
		targetSet: newTargetSet(obj, cfg.CIDRs),
		cfg:       cfg,
		obj:       obj,
		manager:   FieldManager(obj.Kind, obj.Key),
		genID:     generatorID(obj.Kind, obj.Key),
		max:       cfg.MaxTracked,
		retry:     cfg.InvalidRetry,
		tracked:   map[outKey]ipamv1alpha1.GeneratedObject{},
		matched:   map[types.NamespacedName]struct{}{},
		invalid:   map[types.NamespacedName]string{},
		members:   map[string][]types.NamespacedName{},
		keyWarned: map[types.NamespacedName]string{}, warned: map[types.NamespacedName]string{},
		written: map[outKey]string{},
	}
	if r.max <= 0 {
		r.max = ipamv1alpha1.MaxTrackedObjects
	}
	if r.retry <= 0 {
		r.retry = DefaultInvalidRetry
	}
	switch {
	case obj.Kind.Namespaced() && obj.Generate.Namespace != "":
		r.setupErr = fmt.Errorf("spec.namespace is not supported by an AllowListGenerate, which writes in its own namespace (%s): use a ClusterAllowListGenerate to write in another one", obj.Key.Namespace)
	case r.selectorErr != nil:
		r.setupErr = fmt.Errorf("spec.targetRef.selector: %w", r.selectorErr)
	}
	// The first error is the one reported: a later one does not hide it.
	fail := func(err error) {
		if r.setupErr == nil {
			r.setupErr = err
		}
	}
	if err := json.Unmarshal(obj.Generate.Template.Raw, &r.tree); err != nil || r.tree == nil {
		fail(fmt.Errorf("spec.template must be an object: %v", err))
	} else if apiVersion, kind, err := constGVK(context.Background(), cfg.Engine, r.tree); err != nil {
		fail(err)
	} else if gv, err := schema.ParseGroupVersion(apiVersion); err != nil {
		fail(fmt.Errorf("spec.template.apiVersion: %w", err))
	} else {
		r.outGVK = gv.WithKind(kind)
	}
	r.seed()
	return r
}

// seed takes up what the previous controller recorded: after a restart the list is the one Cleanup
// and the stale-object detection read, and an unchanged state is not written again.
func (r *generateReconciler) seed() {
	var status ipamv1alpha1.AllowListGenerateStatus
	switch o := r.obj.Source.(type) {
	case *ipamv1alpha1.AllowListGenerate:
		status = o.Status
	case *ipamv1alpha1.ClusterAllowListGenerate:
		status = o.Status
	}
	r.status = *status.DeepCopy()
	r.status.Conditions = ownConditions(r.status.Conditions)
	for _, g := range status.Generated {
		r.tracked[keyOf(g.APIVersion, g.Kind, g.Namespace, g.Name)] = g
		if t := targetOfSource(g.Source); g.Group == "" && t.Name != "" {
			r.matched[t] = struct{}{}
		}
	}
	r.truncated = apimeta.IsStatusConditionTrue(status.Conditions, ipamv1alpha1.ConditionStatusTruncated)
}

// watch adds what the reconciler listens to besides the targets: CIDRs and ClusterCIDRs objects,
// mapped to the targets that name them, and the generated kind, mapped to the target each object
// was generated for, so that an object someone deleted or changed is put back. The controller
// ignores the echo of its own writes.
//
// It fails when the generated kind is not served (yet): the Supervisor then reports KindNotFound and
// builds the controller again later, so the watch is registered once the kind is there, and no
// controller runs meanwhile that would generate objects it cannot watch.
func (r *generateReconciler) watch(b *dcrbuilder.Builder) error {
	b.Watches(ipamv1alpha1.GroupVersion.WithKind("CIDRs"), dcrhandler.EnqueueRequestsFromMapFunc(r.mapCIDRs(false)))
	b.Watches(ipamv1alpha1.GroupVersion.WithKind("ClusterCIDRs"), dcrhandler.EnqueueRequestsFromMapFunc(r.mapCIDRs(true)))
	if r.setupErr != nil {
		return nil // reported as Invalid at each reconcile
	}
	if _, err := r.resolveOutMapping(); err != nil {
		return err
	}
	b.Watches(r.outGVK, dcrhandler.EnqueueRequestsFromMapFunc(r.mapOutput), dcrbuilder.WithPredicates(dcrpredicate.Funcs{
		CreateFunc: func(e dcrevent.CreateEvent) bool { return !r.isOwnWrite(e.Object) },
		UpdateFunc: func(e dcrevent.UpdateEvent) bool { return !r.isOwnWrite(e.ObjectNew) },
	}))
	return nil
}

// RequiredAccess implements AccessRequirer: the generated kind is watched in every namespace, read
// and swept (list), created, applied (patch) and deleted in the scope of the object.
func (r *generateReconciler) RequiredAccess() []Access {
	if r.setupErr != nil {
		return nil // reported as Invalid at each reconcile; no kind to ask about
	}
	return []Access{
		{Kind: r.outGVK, Verbs: []string{"get", "list", "watch"}},
		{Kind: r.outGVK, Namespace: r.scopeNamespace(), Verbs: []string{"create", "patch", "delete"}},
	}
}

func (r *generateReconciler) isOwnWrite(o dcrclient.Object) bool {
	r.wmu.RLock()
	defer r.wmu.RUnlock()
	return r.written[r.keyOfObject(o)] == o.GetResourceVersion()
}

func (r *generateReconciler) keyOfObject(o dcrclient.Object) outKey {
	return keyOf(r.outGVK.GroupVersion().String(), r.outGVK.Kind, o.GetNamespace(), o.GetName())
}

func (r *generateReconciler) setWritten(key outKey, version string) {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	if version == "" {
		delete(r.written, key)
		return
	}
	r.written[key] = version
}

// mapOutput maps an event of a generated object to the target it was generated for: the one the
// status records, else the one its ownership labels name.
func (r *generateReconciler) mapOutput(_ context.Context, o dcrclient.Object) []dcrreconcile.Request {
	r.mu.Lock()
	e, ok := r.tracked[r.keyOfObject(o)]
	var members []types.NamespacedName
	if ok && e.Group != "" {
		members = r.members[e.Group]
	}
	r.mu.Unlock()
	var target types.NamespacedName
	switch {
	case ok && e.Group != "":
		// The object of a group is put back by any of its members, which renders it from all.
		if len(members) == 0 {
			return nil
		}
		target = members[0]
	case ok:
		target = targetOfSource(e.Source)
	default:
		// An object nothing recorded (someone made it with our labels): the label is labelSafe of the
		// name, equal to it unless the name is over 63 characters, when the target found is a
		// guess that reconciles to nothing. The objects that were recorded, or taken up at start, are
		// mapped through their source.
		l := o.GetLabels()
		p := r.cfg.AnnotationPrefix
		if l[managedByLabel] != r.cfg.ManagedBy || l[GeneratorLabel(p)] != r.genID || l[OwnerNamespaceLabel(p)] == GroupOwnerNamespace {
			return nil
		}
		target = types.NamespacedName{Namespace: l[OwnerNamespaceLabel(p)], Name: l[OwnerNameLabel(p)]}
	}
	if target.Name == "" {
		return nil
	}
	return []dcrreconcile.Request{{NamespacedName: target}}
}

func (r *generateReconciler) resolveOutMapping() (*apimeta.RESTMapping, error) {
	r.outMu.Lock()
	defer r.outMu.Unlock()
	if r.outMapping != nil {
		return r.outMapping, nil
	}
	m, err := r.obj.Deps.Mapper.RESTMapping(r.outGVK.GroupKind(), r.outGVK.Version)
	if err != nil {
		return nil, fmt.Errorf("the cluster serves no %s of %s: %w", r.outGVK.Kind, r.outGVK.GroupVersion(), err)
	}
	r.outMapping = m
	return m, nil
}

// Reconcile brings the objects generated for one target to the state the generate object describes.
func (r *generateReconciler) Reconcile(ctx context.Context, req dcrreconcile.Request) (dcrreconcile.Result, error) {
	key := req.NamespacedName
	if r.obj.Kind.Namespaced() && key.Namespace != r.obj.Key.Namespace {
		return dcrreconcile.Result{}, nil // a namespaced generate object acts only in its own namespace
	}
	ctx, lookups := withLookup(withMemo(ctx), r.obj, r.cfg.Lookups)
	res, err := r.reconcile(ctx, key)
	return lookups.resync(res, err), err
}

func (r *generateReconciler) reconcile(ctx context.Context, key types.NamespacedName) (dcrreconcile.Result, error) {
	mapping, err := r.resolveMapping()
	if err != nil {
		if isKindNotFound(err) {
			return dcrreconcile.Result{}, nil // the Supervisor reports KindNotFound and tries again
		}
		return dcrreconcile.Result{}, err
	}
	target, err := r.resource(mapping, key.Namespace).Get(ctx, key.Name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return dcrreconcile.Result{}, r.release(ctx, key)
	case err != nil:
		return dcrreconcile.Result{}, err
	}
	if target.GetDeletionTimestamp() != nil {
		if r.grouped() {
			return dcrreconcile.Result{}, r.release(ctx, key) // the group is generated without it from now on
		}
		return dcrreconcile.Result{}, nil // being deleted: not written, and its objects go with it
	}
	// The selector comes first: a configuration error is reported for the targets the object selects,
	// not for every object of the kind.
	if r.selectorErr == nil && !r.selects(target) {
		return dcrreconcile.Result{}, r.release(ctx, key)
	}
	if r.setupErr != nil {
		return r.reject(ctx, key, r.setupErr)
	}

	vars, err := r.vars(ctx, target)
	if err != nil {
		return r.reject(ctx, key, err)
	}
	holds, err := r.holds(ctx, target, vars)
	if err != nil {
		return r.reject(ctx, key, err)
	}
	if !holds {
		return dcrreconcile.Result{}, r.release(ctx, key)
	}
	r.mutate(func() { r.matched[key] = struct{}{} })
	if r.grouped() {
		return r.reconcileGrouped(ctx, key, target, vars)
	}

	objs, err := r.render(ctx, target, vars)
	if failed, ok := template.AsFail(err); ok {
		r.warn(target, failed.Reason, "RenderTemplate", failed.Message)
		log.DefaultLogger.WithContext(ctx).Warnf("%s %s: %s %s/%s left as it is: %s: %s", r.obj.Kind, r.obj.Key, target.GetKind(), target.GetNamespace(), target.GetName(), failed.Reason, failed.Message)
		return dcrreconcile.Result{}, r.settle(ctx, key, nil)
	}
	if err != nil {
		return r.reject(ctx, key, err)
	}
	r.clearWarned(key)
	return r.sync(ctx, key, target, objs)
}

// holds is true when the target is selected, matches and satisfies `when`: the generate object
// acts on it.
func (r *generateReconciler) holds(ctx context.Context, target *unstructured.Unstructured, vars template.Vars) (bool, error) {
	if !r.selects(target) {
		return false, nil
	}
	for _, expr := range []struct{ field, src string }{{"spec.match", r.obj.Targeting.Match}, {"spec.when", r.obj.Targeting.When}} {
		if expr.src == "" {
			continue
		}
		v, err := r.cfg.Engine.Eval(ctx, expr.src, vars)
		if err != nil {
			return false, fmt.Errorf("%s: %w", expr.field, err)
		}
		b, ok := v.(bool)
		if !ok {
			return false, fmt.Errorf("%s: %q evaluates to a %T, not a boolean", expr.field, expr.src, v)
		}
		if !b {
			return false, nil
		}
	}
	return true, nil
}

// vars are the variables of the expressions: .self, and .cidrs, every CIDR the target's groups
// hold.
func (r *generateReconciler) vars(ctx context.Context, target *unstructured.Unstructured) (template.Vars, error) {
	groups, err := r.cfg.CIDRs.FindAllCIDRs(ctx, target.Object)
	if err != nil {
		return nil, err
	}
	cidrs := []string{}
	for _, g := range groups {
		cidrs = append(cidrs, g...)
	}
	return template.Vars{template.VarSelf: target.Object, template.VarCIDRs: cidrs}, nil
}

// sync makes the objects generated for the target exactly objs: each is written when it differs,
// and the ones written before and not rendered now are deleted, after the new ones are in place.
func (r *generateReconciler) sync(ctx context.Context, key types.NamespacedName, target *unstructured.Unstructured, objs rendered) (dcrreconcile.Result, error) {
	mapping, err := r.resolveOutMapping()
	if err != nil {
		return r.reject(ctx, key, err)
	}
	var errs []error
	var invalid []string
	for _, o := range objs {
		if err := r.ensure(ctx, mapping, target, o); err != nil {
			if apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) {
				invalid = append(invalid, fmt.Sprintf("%s: %v", o.key, err))
				continue
			}
			errs = append(errs, err)
		}
	}
	if err := r.removeOutputs(ctx, key, objs.keys()); err != nil {
		errs = append(errs, err)
	}
	if len(invalid) > 0 {
		sort.Strings(invalid)
		msg := fmt.Sprintf("%s: %s", key, invalid[0])
		if len(invalid) > 1 {
			msg += fmt.Sprintf(" (and %d more)", len(invalid)-1)
		}
		log.DefaultLogger.WithContext(ctx).Warnf("%s %s: %s", r.obj.Kind, r.obj.Key, msg)
		errs = append(errs, r.settle(ctx, key, func() { r.invalid[key] = msg }))
		if err := errors.Join(errs...); err != nil {
			return dcrreconcile.Result{}, err
		}
		return dcrreconcile.Result{RequeueAfter: r.retry}, nil
	}
	errs = append(errs, r.settle(ctx, key, nil))
	return dcrreconcile.Result{}, errors.Join(errs...)
}

// ensure writes one rendered object unless it is already in place, and refuses to overwrite an
// object that is not ours.
//
// regarding is the object the Warning Event of a refusal is about: the target, or for a group one of
// its members.
func (r *generateReconciler) ensure(ctx context.Context, m *apimeta.RESTMapping, regarding *unstructured.Unstructured, o output) error {
	res := resourceOf(r.obj.Deps.Dynamic, m, o.key.namespace)
	existing, err := res.Get(ctx, o.key.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		existing, err = nil, nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", o.key, err)
	}

	r.mu.Lock()
	prev, known := r.tracked[o.key]
	r.mu.Unlock()
	if existing != nil {
		if existing.GetDeletionTimestamp() != nil {
			return fmt.Errorf("%s is being deleted: written again once it is gone", o.key)
		}
		if !ours(existing, o.labels) {
			return r.refuse(regarding, o, existing, prev, known)
		}
		if known && prev.State == ipamv1alpha1.TrackedObjectApplied && prev.UID == string(existing.GetUID()) && contains(existing.Object, o.obj) {
			// The same output as the last apply, and the object still holds it: nothing to write.
			if prev.Hash != o.hash || prev.Source != o.source || prev.Group != o.group {
				r.mutate(func() { prev.Hash, prev.Source, prev.Group = o.hash, o.source, o.group; r.tracked[o.key] = prev })
			}
			// A cleanup that failed after the apply is made again here, with no apply.
			cleaned, err := r.dropCreateOwnership(ctx, res, o, existing)
			if err != nil {
				return err
			}
			if cleaned.GetResourceVersion() != existing.GetResourceVersion() {
				r.setWritten(o.key, cleaned.GetResourceVersion())
			}
			return nil
		}
	}

	body := &unstructured.Unstructured{Object: runtimeCopy(o.obj)}
	body.SetAPIVersion(o.key.apiVersion)
	body.SetKind(o.key.kind)
	applied, err := r.write(ctx, res, o, body, existing)
	if err != nil {
		return err
	}
	// What was written is recorded before anything else is tried: the object exists and carries our
	// labels, so the status must say so whatever happens next.
	r.setWritten(o.key, applied.GetResourceVersion())
	log.DefaultLogger.WithContext(ctx).Infof("%s %s: generated %s %s/%s for %s", r.obj.Kind, r.obj.Key, applied.GetKind(), applied.GetNamespace(), applied.GetName(), o.describe())
	r.mutate(func() {
		e := entryOf(applied, o)
		e.State, e.Hash, e.LastApplied = ipamv1alpha1.TrackedObjectApplied, o.hash, now()
		r.tracked[o.key] = e
	})
	cleaned, err := r.dropCreateOwnership(ctx, res, o, applied)
	if err != nil {
		return err // retried by the next reconcile, which finds the object in place and cleans it
	}
	if cleaned.GetResourceVersion() != applied.GetResourceVersion() {
		r.setWritten(o.key, cleaned.GetResourceVersion())
		r.mutate(func() {
			e := r.tracked[o.key]
			e.ResourceVersion = cleaned.GetResourceVersion()
			r.tracked[o.key] = e
		})
	}
	return nil
}

// errRaced is the error of a write that found the object in another state than the one it checked
// (someone created or changed it in between): nothing was written, and the reconcile is tried again,
// which checks whose the object is.
var errRaced = errors.New("changed meanwhile")

// write puts body in place of existing (nil: there is no such object). The ownership check was made
// on what was read, so the write must fail if the object is not that one any more, or a foreign
// object created between the read and the write would be overwritten by a forced apply:
//
//   - a new object is created, which fails when the name was taken meanwhile, and then applied;
//   - an existing one is applied with the resourceVersion that was read, which fails when it changed.
//
// The apply is forced: the object is ours as a whole, so a field another manager took (a kubectl
// edit of a rule) is taken back; whose the object is was decided by the labels.
//
// A create leaves the fields it set owned by an Update entry of the manager, next to the apply's: a
// field dropped from the template would then never be removed. dropCreateOwnership removes that
// entry once the apply has taken the fields; it is separate so that a failure of it cannot lose
// track of the object just written.
func (r *generateReconciler) write(ctx context.Context, res dynamic.ResourceInterface, o output, body, existing *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	if existing != nil {
		body.SetResourceVersion(existing.GetResourceVersion())
	} else {
		_, err := res.Create(ctx, body.DeepCopy(), metav1.CreateOptions{FieldManager: r.manager})
		if apierrors.IsAlreadyExists(err) {
			return nil, fmt.Errorf("%s: %w: it was created by someone else", o.key, errRaced)
		}
		if err != nil {
			return nil, err
		}
	}
	applied, err := res.Apply(ctx, o.key.name, body, metav1.ApplyOptions{FieldManager: r.manager, Force: true})
	if apierrors.IsConflict(err) {
		return nil, fmt.Errorf("%s: %w: %v", o.key, errRaced, err)
	}
	return applied, err
}

// dropCreateOwnership removes the Update entries of the manager from the managedFields of an object
// it just applied, which the apply owns as a whole. It is made at the version the apply returned.
func (r *generateReconciler) dropCreateOwnership(ctx context.Context, res dynamic.ResourceInterface, o output, applied *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	var drop []int
	for i, f := range applied.GetManagedFields() {
		if f.Manager == r.manager && f.Operation == metav1.ManagedFieldsOperationUpdate {
			drop = append(drop, i)
		}
	}
	if len(drop) == 0 {
		return applied, nil
	}
	ops := []map[string]any{{"op": "test", "path": "/metadata/resourceVersion", "value": applied.GetResourceVersion()}}
	for j := len(drop) - 1; j >= 0; j-- { // from the end: the indexes of the others stay valid
		ops = append(ops, map[string]any{"op": "remove", "path": fmt.Sprintf("/metadata/managedFields/%d", drop[j])})
	}
	patch, err := json.Marshal(ops)
	if err != nil {
		return nil, err
	}
	cleaned, err := res.Patch(ctx, o.key.name, types.JSONPatchType, patch, metav1.PatchOptions{FieldManager: r.manager})
	if err != nil {
		return nil, fmt.Errorf("give the apply the ownership of the fields of %s: %w", o.key, err)
	}
	return cleaned, nil
}

// refuse records that the object a target would get exists and is not ours: nothing is written, and
// the target gets one Warning Event (not one per reconcile). A retry cannot fix it, only removing or
// renaming one of the objects can, and the watch of the generated kind then reconciles the target.
func (r *generateReconciler) refuse(target *unstructured.Unstructured, o output, existing *unstructured.Unstructured, prev ipamv1alpha1.GeneratedObject, known bool) error {
	first := !known || prev.State != ipamv1alpha1.TrackedObjectConflict || prev.UID != string(existing.GetUID())
	if first {
		msg := fmt.Sprintf("%s %s/%s already exists and doesn't belong to %s %s, left as it is", o.key.kind, o.key.namespace, o.key.name, r.obj.Kind, r.obj.Key)
		recordEvent(r.obj.Deps.Events, target, corev1.EventTypeWarning, ReasonPolicyConflict, "WritePolicy", msg)
		log.DefaultLogger.Warnf("%s %s: %s", r.obj.Kind, r.obj.Key, msg)
	}
	r.mutate(func() {
		e := entryOf(existing, o)
		e.State, e.Hash = ipamv1alpha1.TrackedObjectConflict, ""
		r.tracked[o.key] = e
	})
	r.setWritten(o.key, "")
	return nil
}

// entryOf is the status entry of an object written, or refused, for an output.
func entryOf(u *unstructured.Unstructured, o output) ipamv1alpha1.GeneratedObject {
	return ipamv1alpha1.GeneratedObject{
		TrackedObject: ipamv1alpha1.TrackedObject{
			APIVersion: u.GetAPIVersion(), Kind: u.GetKind(), Namespace: u.GetNamespace(), Name: u.GetName(),
			UID: string(u.GetUID()), ObservedGeneration: u.GetGeneration(), ResourceVersion: u.GetResourceVersion(),
		},
		Source: o.source,
		Group:  o.group,
	}
}

// removeOutputs deletes the objects recorded for the target that are not in keep, and forgets
// them. An entry that records a conflict is a foreign object: it is forgotten, never deleted.
func (r *generateReconciler) removeOutputs(ctx context.Context, target types.NamespacedName, keep map[outKey]struct{}) error {
	r.mu.Lock()
	var todo []ipamv1alpha1.GeneratedObject
	for k, e := range r.tracked {
		if _, kept := keep[k]; !kept && ownerOf(e) == target {
			todo = append(todo, e)
		}
	}
	r.mu.Unlock()
	sort.Slice(todo, func(i, j int) bool { return trackedKey(todo[i]).String() < trackedKey(todo[j]).String() })

	var errs []error
	for _, e := range todo {
		if e.State != ipamv1alpha1.TrackedObjectConflict {
			if err := r.deleteGenerated(ctx, e); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		k := trackedKey(e)
		r.setWritten(k, "")
		r.mutate(func() { delete(r.tracked, k) })
	}
	return errors.Join(errs...)
}

func trackedKey(e ipamv1alpha1.GeneratedObject) outKey {
	return keyOf(e.APIVersion, e.Kind, e.Namespace, e.Name)
}

// deleteGenerated deletes a recorded object if it is still the one this generate object created:
// the UID precondition makes sure the object deleted is the one checked, not one created under the
// same name in between. One that is not ours any more is left alone.
func (r *generateReconciler) deleteGenerated(ctx context.Context, e ipamv1alpha1.GeneratedObject) error {
	gv, err := schema.ParseGroupVersion(e.APIVersion)
	if err != nil {
		return nil
	}
	m, err := r.obj.Deps.Mapper.RESTMapping(schema.GroupKind{Group: gv.Group, Kind: e.Kind}, gv.Version)
	if err != nil {
		if isKindNotFound(err) {
			return nil // the kind is gone, so are its objects
		}
		return err
	}
	owner := ownerOf(e)
	return r.deleteIfGenerated(ctx, resourceOf(r.obj.Deps.Dynamic, m, e.Namespace), e.Name, &owner)
}

// deleteIfGenerated deletes the object name if it carries the labels this generate object put on it
// for owner (any target when owner is nil).
func (r *generateReconciler) deleteIfGenerated(ctx context.Context, res dynamic.ResourceInterface, name string, owner *types.NamespacedName) error {
	existing, err := res.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !r.generated(existing, owner) {
		return nil
	}
	uid := existing.GetUID()
	err = res.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete %s %s/%s: %w", existing.GetKind(), existing.GetNamespace(), name, err)
	}
	log.DefaultLogger.WithContext(ctx).Infof("%s %s: deleted %s %s/%s", r.obj.Kind, r.obj.Key, existing.GetKind(), existing.GetNamespace(), name)
	return nil
}

// release handles a target that no longer matches, does not satisfy `when`, or is gone: what was
// generated for it is deleted.
func (r *generateReconciler) release(ctx context.Context, key types.NamespacedName) error {
	r.cfg.CIDRs.Forget(key.Namespace, r.obj.Target.Kind, key.Name)
	var errs []error
	if r.grouped() {
		r.mutate(func() { delete(r.keyWarned, key) })
		r.clearWarned(key)
		// The groups it was in are generated without it, before its own objects (the ones of a
		// target that was alone) go.
		_, err := r.syncGroups(ctx, key, nil, nil)
		errs = append(errs, err)
	}
	errs = append(errs, r.removeOutputs(ctx, key, nil))
	errs = append(errs, r.settle(ctx, key, func() { delete(r.matched, key) }))
	return errors.Join(errs...)
}

// reject records that the target cannot be rendered or applied, with the CEL or API server error,
// and tries again later.
func (r *generateReconciler) reject(ctx context.Context, key types.NamespacedName, cause error) (dcrreconcile.Result, error) {
	if err := ctx.Err(); err != nil {
		return dcrreconcile.Result{}, err // the controller is stopping: not the target's fault
	}
	log.DefaultLogger.WithContext(ctx).Warnf("%s %s: %s/%s: %v", r.obj.Kind, r.obj.Key, key.Namespace, key.Name, cause)
	msg := fmt.Sprintf("%s: %v", key, cause)
	err := r.settle(ctx, key, func() { r.invalid[key] = msg })
	return dcrreconcile.Result{RequeueAfter: r.retry}, err
}

// warn records a Warning Event about target, unless the last one for it said the same: a target
// that stays failed is reported when that starts, not at every reconcile.
func (r *generateReconciler) warn(target *unstructured.Unstructured, reason, action, note string) {
	key := types.NamespacedName{Namespace: target.GetNamespace(), Name: target.GetName()}
	signature := reason + "\x00" + note
	r.mu.Lock()
	same := r.warned[key] == signature
	r.warned[key] = signature
	r.mu.Unlock()
	if !same {
		recordEvent(r.obj.Deps.Events, target, corev1.EventTypeWarning, reason, action, note)
	}
}

// clearWarned forgets what was reported about key: the next warning is new.
func (r *generateReconciler) clearWarned(key types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.warned, key)
}

// mutate changes the state under its lock.
func (r *generateReconciler) mutate(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f()
}

// settle ends the reconcile of key: it applies change to the state (the target is no longer
// invalid unless change says so), and writes the status when it differs from what the API holds.
func (r *generateReconciler) settle(ctx context.Context, key types.NamespacedName, change func()) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.invalid, key)
	if change != nil {
		change()
	}
	return r.writeStatusLocked(ctx)
}

// writeStatusLocked writes the status the state describes, unless the API already holds it.
func (r *generateReconciler) writeStatusLocked(ctx context.Context) error {
	desired := r.buildStatus()
	if sameGenerateStatus(r.status, desired) {
		return nil
	}
	if err := writeStatus(ctx, r.obj.Deps.Client, r.obj.Source, desired); err != nil {
		return err
	}
	r.status = desired
	return nil
}

// buildStatus is the status of the current state. Entries are in identity order, capped at max.
func (r *generateReconciler) buildStatus() ipamv1alpha1.AllowListGenerateStatus {
	entries := make([]ipamv1alpha1.GeneratedObject, 0, len(r.tracked))
	outputs, conflicts := int32(0), []string{}
	for _, e := range r.tracked {
		entries = append(entries, e)
		switch e.State {
		case ipamv1alpha1.TrackedObjectApplied:
			outputs++
		case ipamv1alpha1.TrackedObjectConflict:
			conflicts = append(conflicts, trackedKey(e).String())
		}
	}
	sort.Slice(entries, func(i, j int) bool { return trackedKey(entries[i]).String() < trackedKey(entries[j]).String() })
	sort.Strings(conflicts)
	r.truncated = len(entries) > r.max
	if r.truncated {
		entries = entries[:r.max]
	}
	if len(entries) == 0 {
		entries = nil
	}
	st := ipamv1alpha1.AllowListGenerateStatus{AllowListStatus: ipamv1alpha1.AllowListStatus{
		ObservedGeneration: r.obj.Generation,
		MatchedTargets:     int32(len(r.matched)),
		Outputs:            outputs,
	}, Generated: entries}

	at := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
	prev := r.status.Conditions
	gen := r.obj.Generation
	add := func(typ string, status metav1.ConditionStatus, reason, msg string) {
		st.Conditions = append(st.Conditions, condition(prev, at, gen, typ, status, reason, msg))
	}
	invalid := r.invalidMessage()
	switch {
	case invalid != "":
		add(ipamv1alpha1.ConditionReady, metav1.ConditionFalse, "Invalid", "an expression or a rendered object of a target is rejected, see the Invalid condition")
	case len(conflicts) > 0:
		add(ipamv1alpha1.ConditionReady, metav1.ConditionFalse, "Conflict", "an object to generate exists and is not ours, see the Conflict condition")
	default:
		add(ipamv1alpha1.ConditionReady, metav1.ConditionTrue, "Reconciled", "every matching target has its objects")
	}
	if len(conflicts) > 0 {
		add(ipamv1alpha1.ConditionConflict, metav1.ConditionTrue, "ObjectNotOurs",
			fmt.Sprintf("%d object(s) not written, they exist without the ownership labels of their target (nothing was changed; the Warning Event of each target names it): %s", len(conflicts), listOf(conflicts)))
	}
	if invalid != "" {
		add(ipamv1alpha1.ConditionInvalid, metav1.ConditionTrue, "InvalidTemplate", invalid)
	}
	if r.truncated {
		add(ipamv1alpha1.ConditionStatusTruncated, metav1.ConditionTrue, "TooManyObjects",
			fmt.Sprintf("%d objects are tracked, the first %d are listed in status.generated; matchedTargets and outputs count them all", len(r.tracked), r.max))
	}
	return st
}

// invalidMessage is the message of the Invalid condition: the first rejected target and how many
// there are, "" when none.
func (r *generateReconciler) invalidMessage() string {
	if len(r.invalid) == 0 {
		return ""
	}
	keys := make([]types.NamespacedName, 0, len(r.invalid))
	for k := range r.invalid {
		keys = append(keys, k)
	}
	sortKeys(keys)
	msg := r.invalid[keys[0]]
	if len(keys) > 1 {
		msg += fmt.Sprintf(" (and %d more)", len(keys)-1)
	}
	return msg
}

// sameGenerateStatus compares what the controller decides, ignoring the transition times of
// conditions.
func sameGenerateStatus(a, b ipamv1alpha1.AllowListGenerateStatus) bool {
	return a.ObservedGeneration == b.ObservedGeneration && a.MatchedTargets == b.MatchedTargets && a.Outputs == b.Outputs &&
		apiequality.Semantic.DeepEqual(a.Generated, b.Generated) && sameDecision(ownConditions(a.Conditions), b.Conditions)
}
