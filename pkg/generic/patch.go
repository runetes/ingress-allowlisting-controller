package generic

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"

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

// Reasons of the Warning Events of a patch controller. A fail(reason, message) of the template
// brings its own reason.
const (
	// ReasonPatchConflict: the API server refused the apply because another field manager owns a
	// field the patch sets. Nothing was changed.
	ReasonPatchConflict = "AllowlistPatchConflict"
)

// DefaultInvalidRetry is how soon a target whose expressions or rendered object were rejected is
// tried again: a CIDRs object it reads, or the API server's schema, may have changed.
const DefaultInvalidRetry = time.Minute

// PatchConfig configures the patch controllers.
type PatchConfig struct {
	// Engine evaluates the expressions of the objects.
	Engine *template.Engine
	// CIDRs resolves the groups a target names. It must be the Resolver of Engine.
	CIDRs CIDRSource
	// MaxTracked caps status.patched; MaxTrackedObjects when zero.
	MaxTracked int
	// InvalidRetry is DefaultInvalidRetry when zero.
	InvalidRetry time.Duration
}

// NewPatchFactory returns the Factory of the AllowListPatch and ClusterAllowListPatch kinds.
//
// The reconciler of an object receives the name of one target. It reads the target (a Get per
// reconcile: dcr is metadata-only), decides whether it matches (label selector, then `match`), and
// whether `when` holds, renders `patch` and applies it server-side under the field manager
// allowlist-patch/<namespace>.<name>, without forcing: a field another manager owns refuses the
// apply and is reported (Warning Event, Conflict condition), never overwritten.
//
// An unchanged render writes nothing: no apply, no status update, no Event. The reconciler records
// every object it patched in status.patched, which Cleanup and onRemoval: Revert read.
func NewPatchFactory(cfg PatchConfig) Factory {
	return func(obj Object, b *dcrbuilder.Builder) (dcrreconcile.Reconciler, error) {
		if obj.Patch == nil {
			return nil, fmt.Errorf("generic: %s %s is not a patch object", obj.Kind, obj.Key)
		}
		r := newPatchReconciler(cfg, obj)
		r.watch(b)
		return r, nil
	}
}

// patchReconciler reconciles the targets of one AllowListPatch or ClusterAllowListPatch.
type patchReconciler struct {
	cfg     PatchConfig
	obj     Object
	manager string
	max     int
	retry   time.Duration

	// Configuration errors found when the snapshot was taken, reported as Invalid at each reconcile.
	tree     map[string]any
	selector labels.Selector
	setupErr error

	mapMu   sync.Mutex
	mapping *apimeta.RESTMapping

	// mu guards the state below; it is held while the status is written, so concurrent targets
	// write one after the other, each the latest state.
	mu        sync.Mutex
	tracked   map[types.NamespacedName]ipamv1alpha1.PatchedObject
	matched   map[types.NamespacedName]struct{}
	invalid   map[types.NamespacedName]string
	warned    map[types.NamespacedName]string // the last Warning Event of each target, to record a repeat once
	truncated bool
	status    ipamv1alpha1.AllowListPatchStatus // what the API holds, as far as this reconciler knows

	// written holds the resourceVersion each target had after this reconciler's last apply, so the
	// watch ignores its own writes.
	wmu     sync.RWMutex
	written map[types.NamespacedName]string
}

func newPatchReconciler(cfg PatchConfig, obj Object) *patchReconciler {
	r := &patchReconciler{
		cfg:     cfg,
		obj:     obj,
		manager: FieldManager(obj.Kind, obj.Key),
		max:     cfg.MaxTracked,
		retry:   cfg.InvalidRetry,
		tracked: map[types.NamespacedName]ipamv1alpha1.PatchedObject{},
		matched: map[types.NamespacedName]struct{}{},
		invalid: map[types.NamespacedName]string{},
		warned:  map[types.NamespacedName]string{},
		written: map[types.NamespacedName]string{},
	}
	if r.max <= 0 {
		r.max = ipamv1alpha1.MaxTrackedObjects
	}
	if r.retry <= 0 {
		r.retry = DefaultInvalidRetry
	}
	if err := json.Unmarshal(obj.Patch.Patch.Raw, &r.tree); err != nil || r.tree == nil {
		r.setupErr = fmt.Errorf("spec.patch must be an object: %v", err)
	}
	var err error
	if r.selector, err = metav1.LabelSelectorAsSelector(obj.Targeting.TargetRef.Selector); err != nil {
		r.setupErr = fmt.Errorf("spec.targetRef.selector: %w", err)
	}
	r.seed()
	return r
}

// seed takes up what the previous controller recorded: after a restart the lists are the ones
// Cleanup and Revert read, and an unchanged state is not written again.
func (r *patchReconciler) seed() {
	var status ipamv1alpha1.AllowListPatchStatus
	switch o := r.obj.Source.(type) {
	case *ipamv1alpha1.AllowListPatch:
		status = o.Status
	case *ipamv1alpha1.ClusterAllowListPatch:
		status = o.Status
	}
	r.status = *status.DeepCopy()
	r.status.Conditions = ownConditions(r.status.Conditions)
	for _, p := range status.Patched {
		key := types.NamespacedName{Namespace: p.Namespace, Name: p.Name}
		r.tracked[key] = p
		if p.State != ipamv1alpha1.TrackedObjectReverted {
			r.matched[key] = struct{}{}
		}
	}
	r.truncated = apimeta.IsStatusConditionTrue(status.Conditions, ipamv1alpha1.ConditionStatusTruncated)
}

// FieldManager is the server-side apply field manager of a patch object:
// allowlist-patch/<namespace>.<name>, with an empty namespace for the cluster kinds. A name the API
// server would cut (128 characters) is shortened with a hash, which keeps it unique.
func FieldManager(kind Kind, key types.NamespacedName) string {
	name := "allowlist-patch/" + key.Namespace + "." + key.Name
	if !kind.Namespaced() {
		name = "allowlist-patch/." + key.Name
	}
	if len(name) <= 128 {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return name[:119] + "-" + hex.EncodeToString(sum[:4])
}

// watch adds what the reconciler listens to besides the targets: CIDRs and ClusterCIDRs objects,
// mapped to the targets that name them, and a filter that ignores the echo of its own writes.
func (r *patchReconciler) watch(b *dcrbuilder.Builder) {
	b.Watches(ipamv1alpha1.GroupVersion.WithKind("CIDRs"), dcrhandler.EnqueueRequestsFromMapFunc(r.mapCIDRs(false)))
	b.Watches(ipamv1alpha1.GroupVersion.WithKind("ClusterCIDRs"), dcrhandler.EnqueueRequestsFromMapFunc(r.mapCIDRs(true)))
	b.WithEventFilter(dcrpredicate.Funcs{
		UpdateFunc: func(e dcrevent.UpdateEvent) bool {
			return e.ObjectNew.GetResourceVersion() != r.writtenVersion(types.NamespacedName{Namespace: e.ObjectNew.GetNamespace(), Name: e.ObjectNew.GetName()})
		},
	})
}

func (r *patchReconciler) writtenVersion(key types.NamespacedName) string {
	r.wmu.RLock()
	defer r.wmu.RUnlock()
	return r.written[key]
}

func (r *patchReconciler) setWritten(key types.NamespacedName, version string) {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	if version == "" {
		delete(r.written, key)
		return
	}
	r.written[key] = version
}

// mapCIDRs maps a change of a CIDRs (clustered false) or ClusterCIDRs object to the targets that
// name it in their allowlist annotations.
func (r *patchReconciler) mapCIDRs(clustered bool) dcrhandler.MapFunc {
	return func(ctx context.Context, o dcrclient.Object) []dcrreconcile.Request {
		mapping, err := r.resolveMapping()
		if err != nil {
			return nil
		}
		ns := r.scopeNamespace()
		if !clustered {
			switch {
			case ns == "":
				ns = o.GetNamespace()
			case ns != o.GetNamespace():
				return nil // a CIDRs object of another namespace: not read by this object's targets
			}
		}
		opts := metav1.ListOptions{LabelSelector: r.selector.String()}
		var list *unstructured.UnstructuredList
		err = retry.OnError(listBackoff, func(error) bool { return ctx.Err() == nil }, func() error {
			var err error
			list, err = r.resource(mapping, ns).List(ctx, opts)
			return err
		})
		if err != nil {
			// A map function cannot fail, and a change dropped here would leave a target with a
			// stale allowlist. The targets this object patched are the ones at risk, and they are
			// known without the API: reconcile them all.
			log.DefaultLogger.WithContext(ctx).Errorf("%s %s: listing %s after the change of %s failed (%v): reconciling the %d targets it patched",
				r.obj.Kind, r.obj.Key, r.obj.Target.Kind, o.GetName(), err, len(r.knownTargets()))
			return r.knownTargets()
		}
		var requests []dcrreconcile.Request
		for i := range list.Items {
			t := &list.Items[i]
			if !clustered && t.GetNamespace() != o.GetNamespace() {
				continue
			}
			if r.cfg.CIDRs.References(t, clustered, o.GetName()) {
				requests = append(requests, dcrreconcile.Request{NamespacedName: types.NamespacedName{Namespace: t.GetNamespace(), Name: t.GetName()}})
			}
		}
		return requests
	}
}

// listBackoff is how a failed list of targets is tried again before falling back to the targets
// the object patched.
var listBackoff = wait.Backoff{Duration: 100 * time.Millisecond, Factor: 2, Steps: 4}

// knownTargets are the requests for every target the object tracks, from its own state.
func (r *patchReconciler) knownTargets() []dcrreconcile.Request {
	r.mu.Lock()
	keys := make([]types.NamespacedName, 0, len(r.tracked))
	for k := range r.tracked {
		keys = append(keys, k)
	}
	r.mu.Unlock()
	sortKeys(keys)
	out := make([]dcrreconcile.Request, len(keys))
	for i, k := range keys {
		out[i] = dcrreconcile.Request{NamespacedName: k}
	}
	return out
}

// scopeNamespace is the namespace the object acts in: its own for AllowListPatch, every one ("")
// for ClusterAllowListPatch.
func (r *patchReconciler) scopeNamespace() string {
	if r.obj.Kind.Namespaced() {
		return r.obj.Key.Namespace
	}
	return ""
}

func (r *patchReconciler) resolveMapping() (*apimeta.RESTMapping, error) {
	r.mapMu.Lock()
	defer r.mapMu.Unlock()
	if r.mapping != nil {
		return r.mapping, nil
	}
	m, err := r.obj.Deps.Mapper.RESTMapping(r.obj.Target.GroupKind(), r.obj.Target.Version)
	if err != nil {
		return nil, err
	}
	r.mapping = m
	return m, nil
}

// resource is the client of the targets in namespace ns (ignored for a cluster-scoped kind).
func (r *patchReconciler) resource(m *apimeta.RESTMapping, ns string) dynamic.ResourceInterface {
	res := r.obj.Deps.Dynamic.Resource(m.Resource)
	if m.Scope.Name() == apimeta.RESTScopeNameNamespace {
		return res.Namespace(ns)
	}
	return res
}

// Reconcile brings one target to the state the patch describes.
func (r *patchReconciler) Reconcile(ctx context.Context, req dcrreconcile.Request) (dcrreconcile.Result, error) {
	key := req.NamespacedName
	if r.obj.Kind.Namespaced() && key.Namespace != r.obj.Key.Namespace {
		return dcrreconcile.Result{}, nil // a namespaced patch acts only in its own namespace
	}
	ctx = withMemo(ctx)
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
		return dcrreconcile.Result{}, r.gone(ctx, key)
	case err != nil:
		return dcrreconcile.Result{}, err
	}
	if target.GetDeletionTimestamp() != nil {
		return dcrreconcile.Result{}, nil // being deleted: not written
	}
	if r.setupErr != nil {
		return r.reject(ctx, key, r.setupErr)
	}

	// Until match and when say the target is one to act on, the groups it names are resolved
	// without reporting the missing ones: a target left alone gets no Event and no series.
	quiet := quietly(ctx)
	vars, err := r.vars(quiet, target)
	if err != nil {
		return r.reject(ctx, key, err)
	}
	matches, err := r.matches(quiet, target, vars)
	if err != nil {
		return r.reject(ctx, key, err)
	}
	if !matches {
		return dcrreconcile.Result{}, r.unmatched(ctx, mapping, key, target)
	}
	r.mutate(func() { r.matched[key] = struct{}{} })

	if when := r.obj.Targeting.When; when != "" {
		holds, err := r.evalBool(quiet, "spec.when", when, vars)
		if err != nil {
			return r.reject(ctx, key, err)
		}
		if !holds {
			return dcrreconcile.Result{}, r.settle(ctx, key, nil) // left as it is
		}
	}
	if err := r.cfg.CIDRs.Report(ctx, target); err != nil {
		return r.reject(ctx, key, err)
	}

	rendered, err := r.render(ctx, vars)
	if failed, ok := template.AsFail(err); ok {
		r.warn(target, failed.Reason, "RenderPatch", failed.Message)
		log.DefaultLogger.WithContext(ctx).Warnf("%s %s: %s %s/%s left as it is: %s: %s", r.obj.Kind, r.obj.Key, target.GetKind(), target.GetNamespace(), target.GetName(), failed.Reason, failed.Message)
		return dcrreconcile.Result{}, r.settle(ctx, key, nil)
	}
	if err != nil {
		return r.reject(ctx, key, err)
	}
	hash, err := template.Hash(rendered)
	if err != nil {
		return r.reject(ctx, key, err)
	}

	r.mu.Lock()
	entry, known := r.tracked[key]
	r.mu.Unlock()
	if known && entry.State == ipamv1alpha1.TrackedObjectApplied && entry.Hash == hash &&
		entry.UID == string(target.GetUID()) && contains(target.Object, rendered) {
		// The same output as the last apply, and the target still holds it: nothing to write.
		r.clearWarned(key)
		return dcrreconcile.Result{}, r.settle(ctx, key, nil)
	}

	applied, err := r.apply(ctx, mapping, target, rendered)
	switch {
	case apierrors.IsConflict(err):
		r.warn(target, ReasonPatchConflict, "ApplyPatch",
			fmt.Sprintf("%s %s was refused: another field manager owns a field it sets, nothing was changed: %v", r.obj.Kind, r.obj.Key, err))
		return dcrreconcile.Result{}, r.settle(ctx, key, func() {
			e := r.entryFor(target, entry, known)
			e.State, e.Hash = ipamv1alpha1.TrackedObjectConflict, ""
			r.tracked[key] = e
		})
	case apierrors.IsNotFound(err):
		return dcrreconcile.Result{}, r.gone(ctx, key)
	case apierrors.IsInvalid(err) || apierrors.IsBadRequest(err):
		return r.reject(ctx, key, err)
	case err != nil:
		return dcrreconcile.Result{}, fmt.Errorf("apply %s %s: %w", r.obj.Kind, r.obj.Key, err)
	}
	r.setWritten(key, applied.GetResourceVersion())
	r.clearWarned(key)
	log.DefaultLogger.WithContext(ctx).Infof("%s %s: patched %s %s/%s", r.obj.Kind, r.obj.Key, applied.GetKind(), applied.GetNamespace(), applied.GetName())
	return dcrreconcile.Result{}, r.settle(ctx, key, func() {
		e := r.entryFor(applied, entry, known)
		e.State, e.Hash = ipamv1alpha1.TrackedObjectApplied, hash
		e.LastApplied = now()
		r.tracked[key] = e
	})
}

// now is the time of a write, to the second: that is what the status keeps, so it compares equal
// to what is read back.
func now() *metav1.Time {
	t := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
	return &t
}

// entryFor is the tracked entry of u, keeping what the previous entry recorded.
func (r *patchReconciler) entryFor(u *unstructured.Unstructured, previous ipamv1alpha1.PatchedObject, known bool) ipamv1alpha1.PatchedObject {
	e := ipamv1alpha1.PatchedObject{}
	if known {
		e = previous
	}
	e.APIVersion, e.Kind, e.Namespace, e.Name = u.GetAPIVersion(), u.GetKind(), u.GetNamespace(), u.GetName()
	e.UID = string(u.GetUID())
	e.ObservedGeneration = u.GetGeneration()
	e.ResourceVersion = u.GetResourceVersion()
	return e
}

// vars are the variables of the expressions: .self, and .cidrs, every CIDR the target's groups
// hold.
func (r *patchReconciler) vars(ctx context.Context, target *unstructured.Unstructured) (template.Vars, error) {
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

// matches is true when the target is selected by the label selector and by `match`.
func (r *patchReconciler) matches(ctx context.Context, target *unstructured.Unstructured, vars template.Vars) (bool, error) {
	if !r.selector.Matches(labels.Set(target.GetLabels())) {
		return false, nil
	}
	if r.obj.Targeting.Match == "" {
		return true, nil
	}
	return r.evalBool(ctx, "spec.match", r.obj.Targeting.Match, vars)
}

func (r *patchReconciler) evalBool(ctx context.Context, field, expr string, vars template.Vars) (bool, error) {
	v, err := r.cfg.Engine.Eval(ctx, expr, vars)
	if err != nil {
		return false, fmt.Errorf("%s: %w", field, err)
	}
	b, ok := v.(bool)
	if !ok {
		return false, fmt.Errorf("%s: %q evaluates to a %T, not a boolean", field, expr, v)
	}
	return b, nil
}

// render evaluates spec.patch: a tree of the shape of the target whose string values are
// expressions.
func (r *patchReconciler) render(ctx context.Context, vars template.Vars) (map[string]any, error) {
	out, err := r.cfg.Engine.Render(ctx, r.tree, vars)
	if err != nil {
		var failed *template.FailError
		if errors.As(err, &failed) {
			return nil, err
		}
		return nil, fmt.Errorf("spec.patch.%w", err)
	}
	m, ok := out.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("spec.patch must render to an object")
	}
	return m, nil
}

// apply sends the rendered patch of one target, server-side, without forcing.
func (r *patchReconciler) apply(ctx context.Context, m *apimeta.RESTMapping, target *unstructured.Unstructured, rendered map[string]any) (*unstructured.Unstructured, error) {
	body := &unstructured.Unstructured{Object: runtimeCopy(rendered)}
	if meta, has := body.Object["metadata"]; has {
		if _, isMap := meta.(map[string]any); !isMap {
			return nil, apierrors.NewBadRequest("spec.patch.metadata must be an object")
		}
	}
	setIdentity(body, target)
	return r.resource(m, target.GetNamespace()).Apply(ctx, target.GetName(), body, metav1.ApplyOptions{FieldManager: r.manager})
}

// setIdentity makes u the object target is: the patch cannot name another one.
func setIdentity(u, target *unstructured.Unstructured) {
	u.SetAPIVersion(target.GetAPIVersion())
	u.SetKind(target.GetKind())
	u.SetName(target.GetName())
	if ns := target.GetNamespace(); ns != "" {
		u.SetNamespace(ns)
	}
}

func runtimeCopy(m map[string]any) map[string]any {
	return (&unstructured.Unstructured{Object: m}).DeepCopy().Object
}

// revertTarget removes the fields this object owns on one target: an apply that sets nothing.
func (r *patchReconciler) revertTarget(ctx context.Context, m *apimeta.RESTMapping, ns, name string) (*unstructured.Unstructured, error) {
	body := &unstructured.Unstructured{Object: map[string]any{}}
	body.SetAPIVersion(r.obj.Target.GroupVersion().String())
	body.SetKind(r.obj.Target.Kind)
	body.SetName(name)
	if ns != "" {
		body.SetNamespace(ns)
	}
	return r.resource(m, ns).Apply(ctx, name, body, metav1.ApplyOptions{FieldManager: r.manager})
}

// unmatched handles a target that no longer matches (or never did): onRemoval decides what
// happens to what was written.
func (r *patchReconciler) unmatched(ctx context.Context, m *apimeta.RESTMapping, key types.NamespacedName, target *unstructured.Unstructured) error {
	r.cfg.CIDRs.Forget(key.Namespace, r.obj.Target.Kind, key.Name)
	r.clearWarned(key)
	r.mu.Lock()
	entry, known := r.tracked[key]
	r.mu.Unlock()
	if !known {
		return r.settle(ctx, key, func() { delete(r.matched, key) })
	}
	l := log.DefaultLogger.WithContext(ctx)
	if r.obj.Patch.OnRemoval != ipamv1alpha1.OnRemovalRevert {
		if entry.State != ipamv1alpha1.TrackedObjectReverted {
			l.Infof("%s %s: %s %s/%s no longer matches: the fields written stay in place (onRemoval: Retain)", r.obj.Kind, r.obj.Key, target.GetKind(), key.Namespace, key.Name)
		}
		r.setWritten(key, "")
		return r.settle(ctx, key, func() { delete(r.tracked, key); delete(r.matched, key) })
	}
	if entry.State == ipamv1alpha1.TrackedObjectReverted {
		return r.settle(ctx, key, func() { delete(r.matched, key) })
	}
	reverted, err := r.revertTarget(ctx, m, key.Namespace, key.Name)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("revert %s %s: %w", r.obj.Kind, r.obj.Key, err)
	}
	if err == nil {
		r.setWritten(key, reverted.GetResourceVersion())
	}
	l.Infof("%s %s: %s %s/%s no longer matches: its fields are removed (onRemoval: Revert)", r.obj.Kind, r.obj.Key, target.GetKind(), key.Namespace, key.Name)
	return r.settle(ctx, key, func() {
		delete(r.matched, key)
		if err != nil {
			delete(r.tracked, key)
			return
		}
		e := r.entryFor(reverted, entry, true)
		e.State, e.Hash, e.LastApplied = ipamv1alpha1.TrackedObjectReverted, "", now()
		r.tracked[key] = e
	})
}

// gone forgets a target that does not exist any more: nothing is left to retain or revert.
func (r *patchReconciler) gone(ctx context.Context, key types.NamespacedName) error {
	r.cfg.CIDRs.Forget(key.Namespace, r.obj.Target.Kind, key.Name)
	r.setWritten(key, "")
	r.clearWarned(key)
	return r.settle(ctx, key, func() { delete(r.tracked, key); delete(r.matched, key) })
}

// reject records that the target cannot be rendered or applied, with the CEL or API server error,
// and tries again later.
func (r *patchReconciler) reject(ctx context.Context, key types.NamespacedName, cause error) (dcrreconcile.Result, error) {
	if err := ctx.Err(); err != nil {
		return dcrreconcile.Result{}, err // the controller is stopping: not the target's fault
	}
	log.DefaultLogger.WithContext(ctx).Warnf("%s %s: %s/%s: %v", r.obj.Kind, r.obj.Key, key.Namespace, key.Name, cause)
	msg := fmt.Sprintf("%s: %v", key, cause)
	err := r.settle(ctx, key, func() { r.invalid[key] = msg })
	return dcrreconcile.Result{RequeueAfter: r.retry}, err
}

// mutate changes the state under its lock.
func (r *patchReconciler) mutate(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f()
}

// settle ends the reconcile of key: it applies change to the state (the target is no longer
// invalid unless change says so), and writes the status when it differs from what the API holds.
func (r *patchReconciler) settle(ctx context.Context, key types.NamespacedName, change func()) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.invalid, key)
	if change != nil {
		change()
	}
	return r.writeStatusLocked(ctx)
}

// Cleanup removes what the patch wrote when its object is deleted: with onRemoval: Revert, the
// fields of the recorded targets, and of the ones past the cap of the status, found through the
// field manager. Retain leaves everything. It reads the lists the reconciler recorded, so exactly
// those objects are reverted, also after a restart.
func (r *patchReconciler) Cleanup(ctx context.Context, _ Object) error {
	if r.obj.Patch.OnRemoval != ipamv1alpha1.OnRemovalRevert {
		return nil
	}
	mapping, err := r.resolveMapping()
	if err != nil {
		if isKindNotFound(err) {
			return nil // the kind is gone, so are its objects
		}
		return err
	}
	r.mu.Lock()
	var todo []types.NamespacedName
	for k, e := range r.tracked {
		if e.State != ipamv1alpha1.TrackedObjectReverted {
			todo = append(todo, k)
		}
	}
	truncated := r.truncated
	r.mu.Unlock()
	sortKeys(todo)

	var errs []error
	for _, k := range todo {
		if err := r.revertLive(ctx, mapping, k.Namespace, k.Name); err != nil {
			errs = append(errs, err)
			continue
		}
		r.mutate(func() { delete(r.tracked, k) })
	}
	if truncated {
		errs = append(errs, r.revertUnlisted(ctx, mapping))
	}
	return errors.Join(errs...)
}

// revertLive reverts one recorded target, unless it is gone or being deleted (an object on its way
// out is not written, here as anywhere).
func (r *patchReconciler) revertLive(ctx context.Context, m *apimeta.RESTMapping, ns, name string) error {
	t, err := r.resource(m, ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if t.GetDeletionTimestamp() != nil {
		return nil
	}
	if _, err := r.revertTarget(ctx, m, ns, name); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// revertUnlisted reverts the targets that hold fields of this object's manager but are not in the
// status, because there were more than the cap. Only the cap makes it needed, and it looks only at
// the targets the selector keeps, in the scope of the object.
func (r *patchReconciler) revertUnlisted(ctx context.Context, m *apimeta.RESTMapping) error {
	list, err := r.resource(m, r.scopeNamespace()).List(ctx, metav1.ListOptions{LabelSelector: r.selector.String()})
	if err != nil {
		return fmt.Errorf("list %s to revert the objects past the cap of the status: %w", r.obj.Target.Kind, err)
	}
	var errs []error
	for i := range list.Items {
		t := &list.Items[i]
		if t.GetDeletionTimestamp() != nil {
			continue
		}
		if !slices.ContainsFunc(t.GetManagedFields(), func(f metav1.ManagedFieldsEntry) bool { return f.Manager == r.manager }) {
			continue
		}
		if _, err := r.revertTarget(ctx, m, t.GetNamespace(), t.GetName()); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// warn records a Warning Event about target, unless the last one for it said the same: a target
// that stays refused or failed is reported when that starts, not at every reconcile. The memory is
// the reconciler's own; after a restart the Event is recorded once more, which the recorder counts
// in the series of the Event it already holds.
func (r *patchReconciler) warn(target *unstructured.Unstructured, reason, action, note string) {
	key := types.NamespacedName{Namespace: target.GetNamespace(), Name: target.GetName()}
	signature := reason + "\x00" + note
	r.mu.Lock()
	same := r.warned[key] == signature
	r.warned[key] = signature
	r.mu.Unlock()
	if !same {
		r.event(target, corev1.EventTypeWarning, reason, action, note)
	}
}

// clearWarned forgets what was reported about key: the next warning is new.
func (r *patchReconciler) clearWarned(key types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.warned, key)
}

// event records an Event about target, related to the patch object. Fire and forget.
func (r *patchReconciler) event(target *unstructured.Unstructured, eventType, reason, action, note string) {
	rec := r.obj.Deps.Events
	if rec == nil {
		return
	}
	regarding := &corev1.ObjectReference{
		APIVersion: target.GetAPIVersion(), Kind: target.GetKind(),
		Namespace: target.GetNamespace(), Name: target.GetName(), UID: target.GetUID(),
	}
	rec.Eventf(regarding, nil, eventType, reason, action, "%s", note)
}

// writeStatusLocked writes the status the state describes, unless the API already holds it.
func (r *patchReconciler) writeStatusLocked(ctx context.Context) error {
	desired := r.buildStatus()
	if sameStatus(r.status, desired) {
		return nil
	}
	if err := writeStatus(ctx, r.obj.Deps.Client, r.obj.Source, desired); err != nil {
		return err
	}
	r.status = desired
	return nil
}

// buildStatus is the status of the current state. Entries are in key order, capped at max.
func (r *patchReconciler) buildStatus() ipamv1alpha1.AllowListPatchStatus {
	keys := make([]types.NamespacedName, 0, len(r.tracked))
	outputs, conflicts := int32(0), []string{}
	for k, e := range r.tracked {
		keys = append(keys, k)
		switch e.State {
		case ipamv1alpha1.TrackedObjectApplied:
			outputs++
		case ipamv1alpha1.TrackedObjectConflict:
			conflicts = append(conflicts, k.String())
		}
	}
	sortKeys(keys)
	sort.Strings(conflicts)
	r.truncated = len(keys) > r.max
	if r.truncated {
		keys = keys[:r.max]
	}
	st := ipamv1alpha1.AllowListPatchStatus{AllowListStatus: ipamv1alpha1.AllowListStatus{
		ObservedGeneration: r.obj.Generation,
		MatchedTargets:     int32(len(r.matched)),
		Outputs:            outputs,
	}}
	for _, k := range keys {
		st.Patched = append(st.Patched, r.tracked[k])
	}

	at := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
	prev := r.status.Conditions
	gen := r.obj.Generation
	add := func(typ string, status metav1.ConditionStatus, reason, msg string) {
		st.Conditions = append(st.Conditions, condition(prev, at, gen, typ, status, reason, msg))
	}
	invalid := r.invalidMessage()
	switch {
	case invalid != "":
		add(ipamv1alpha1.ConditionReady, metav1.ConditionFalse, "Invalid", "an expression or the rendered patch of a target is rejected, see the Invalid condition")
	case len(conflicts) > 0:
		add(ipamv1alpha1.ConditionReady, metav1.ConditionFalse, "Conflict", "the patch of a target is refused, see the Conflict condition")
	default:
		add(ipamv1alpha1.ConditionReady, metav1.ConditionTrue, "Reconciled", "every matching target is patched")
	}
	if len(conflicts) > 0 {
		add(ipamv1alpha1.ConditionConflict, metav1.ConditionTrue, "FieldConflict",
			fmt.Sprintf("%d target(s) refused, another field manager owns a field the patch sets (nothing was changed; the Warning Event of each names the fields): %s", len(conflicts), listOf(conflicts)))
	}
	if invalid != "" {
		add(ipamv1alpha1.ConditionInvalid, metav1.ConditionTrue, "InvalidPatch", invalid)
	}
	if r.truncated {
		add(ipamv1alpha1.ConditionStatusTruncated, metav1.ConditionTrue, "TooManyObjects",
			fmt.Sprintf("%d objects are tracked, the first %d are listed in status.patched; matchedTargets and outputs count them all", len(r.tracked), r.max))
	}
	return st
}

// invalidMessage is the message of the Invalid condition: the first rejected target and how many
// there are, "" when none.
func (r *patchReconciler) invalidMessage() string {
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

func listOf(items []string) string {
	if len(items) > 3 {
		return strings.Join(items[:3], ", ") + fmt.Sprintf(" and %d more", len(items)-3)
	}
	return strings.Join(items, ", ")
}

func sortKeys(keys []types.NamespacedName) {
	slices.SortFunc(keys, func(a, b types.NamespacedName) int {
		if c := strings.Compare(a.Namespace, b.Namespace); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
}

// sameStatus compares what the controller decides, ignoring the transition times of conditions.
func sameStatus(a, b ipamv1alpha1.AllowListPatchStatus) bool {
	return a.ObservedGeneration == b.ObservedGeneration && a.MatchedTargets == b.MatchedTargets && a.Outputs == b.Outputs &&
		apiequality.Semantic.DeepEqual(a.Patched, b.Patched) && sameDecision(ownConditions(a.Conditions), b.Conditions)
}

// contains reports whether have holds everything want sets: maps by key, lists element by element
// (a list is replaced as a whole by an apply), scalars by value. An empty list or map is held by
// an absent field.
func contains(have, want any) bool {
	switch w := want.(type) {
	case map[string]any:
		h, _ := have.(map[string]any)
		for k, wv := range w {
			if !contains(h[k], wv) {
				return false
			}
		}
		return true
	case []any:
		h, _ := have.([]any)
		if len(h) != len(w) {
			return false
		}
		for i := range w {
			if !contains(h[i], w[i]) {
				return false
			}
		}
		return true
	case nil:
		return have == nil
	}
	if a, ok := number(have); ok {
		b, ok := number(want)
		return ok && a == b
	}
	return have == want
}

func number(v any) (float64, bool) {
	switch n := v.(type) {
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	case float64:
		return n, true
	case uint64:
		return float64(n), true
	}
	return 0, false
}
