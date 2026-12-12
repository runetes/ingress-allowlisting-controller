package generic

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	dcrbuilder "github.com/runetes/dynamic-controller-runtime/pkg/builder"
	dcrcache "github.com/runetes/dynamic-controller-runtime/pkg/cache"
	dcrmanager "github.com/runetes/dynamic-controller-runtime/pkg/manager"
	dcrreconcile "github.com/runetes/dynamic-controller-runtime/pkg/reconcile"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
)

// DefaultKindNotFoundRetry is how soon an object whose target kind is not served by the cluster
// is tried again: the CRD may be installed after the controller started.
const DefaultKindNotFoundRetry = 30 * time.Second

// conditionsManager is the field manager under which the Supervisor owns its conditions
// (LegacyWriterActive, KindNotFound). The controllers that fill the rest of the status use
// their own, so neither removes the other's conditions.
const conditionsManager = "allowlist-patch-supervisor"

// Options configures a Supervisor.
type Options struct {
	// Factory builds the reconciler of each object. Defaults to the patch controller for the patch
	// kinds and the generate controller for the generate kinds.
	Factory Factory
	// AnnotationPrefix is the prefix of the allowlist annotations findAllCIDRS reads, as the
	// --annotation-prefix of the hard-coded writers. Defaults to resolvers.DefaultPrefix.
	AnnotationPrefix string
	// CELCostLimit caps the estimated cost of one expression. Defaults to DefaultCELCostLimit.
	CELCostLimit uint64
	// MaxTracked caps status.patched and status.generated. Defaults to
	// ipamv1alpha1.MaxTrackedObjects.
	MaxTracked int
	// LookupTTL is how long the namespaces lookup() reads are kept, and how often a target whose
	// expressions called lookup() is reconciled again (what lookup() reads is not watched).
	// Defaults to NamespaceLabelsTTL.
	LookupTTL time.Duration
	// Legacy tells which kinds a hard-coded writer is enabled for.
	Legacy LegacyWriters
	// NamePrefix tells several controller instances apart in controller names, as the legacy
	// controllers' name prefix does.
	NamePrefix string
	// KindNotFoundRetry is DefaultKindNotFoundRetry when zero.
	KindNotFoundRetry time.Duration
	// Dynamic is the client of the targets and generated objects. Defaults to one built from the
	// manager's configuration.
	Dynamic dynamic.Interface
}

// Supervisor starts, replaces and removes one dcr controller per patch or generate object.
// It is safe for concurrent use.
type Supervisor struct {
	opts    Options
	deps    Deps
	crmgr   ctrl.Manager
	dcr     dcrmanager.Manager
	factory Factory
	retry   time.Duration

	mu      sync.Mutex
	running map[objectKey]*entry
}

type objectKey struct {
	kind Kind
	key  types.NamespacedName
}

// entry is the controller of one object. Only the Reconcile of the object's own key writes it
// (the work queue serialises a key), under mu so Running can read it.
type entry struct {
	obj Object
	// controller is the dcr controller name; started is false once the controller was removed but
	// Cleanup did not succeed yet.
	controller string
	started    bool
	reconciler dcrreconcile.Reconciler
}

// Running describes the controller of one object.
type Running struct {
	Kind       Kind
	Key        types.NamespacedName
	UID        types.UID
	Generation int64
	// Controller is the name of the dcr controller.
	Controller string
}

// Setup creates the dcr manager, adds it to mgr (so it runs under mgr's leader election, with the
// legacy controllers unchanged) and registers the supervisors of the four kinds on mgr.
func Setup(mgr ctrl.Manager, opts Options) (*Supervisor, error) {
	if opts.KindNotFoundRetry <= 0 {
		opts.KindNotFoundRetry = DefaultKindNotFoundRetry
	}
	if opts.Dynamic == nil {
		dyn, err := dynamic.NewForConfig(mgr.GetConfig())
		if err != nil {
			return nil, fmt.Errorf("generic: build the dynamic client: %w", err)
		}
		opts.Dynamic = dyn
	}
	dcr, err := dcrmanager.New(mgr.GetConfig(), dcrmanager.Options{Logger: mgr.GetLogger().WithName("dcr")})
	if err != nil {
		return nil, fmt.Errorf("generic: build the dcr manager: %w", err)
	}
	s := &Supervisor{
		opts:    opts,
		crmgr:   mgr,
		dcr:     dcr,
		factory: opts.Factory,
		retry:   opts.KindNotFoundRetry,
		running: map[objectKey]*entry{},
		deps: Deps{
			Dynamic: opts.Dynamic,
			Events:  mgr.GetEventRecorder("ingress-allowlisting-controller"),
			Client:  mgr.GetClient(),
			Mapper:  dcr.GetRESTMapper(),
		},
	}
	if opts.Factory == nil {
		f, err := defaultFactory(mgr, opts)
		if err != nil {
			return nil, err
		}
		s.factory = f
	}
	if err := mgr.Add(dcr); err != nil {
		return nil, fmt.Errorf("generic: add the dcr manager: %w", err)
	}
	for _, kind := range Kinds {
		name := strings.ToLower(string(kind))
		if opts.NamePrefix != "" {
			name = opts.NamePrefix + "-" + name
		}
		err := ctrl.NewControllerManagedBy(mgr).
			Named(name).
			For(newAPIObject(kind), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
			Complete(&kindReconciler{s: s, kind: kind})
		if err != nil {
			return nil, fmt.Errorf("generic: set up the %s controller: %w", kind, err)
		}
	}
	return s, nil
}

// Manager is the dcr manager the controllers of the objects run in.
func (s *Supervisor) Manager() dcrmanager.Manager { return s.dcr }

// Informers describes the informers the controllers of the objects hold, one per kind they
// target: it is empty once the last object is gone.
func (s *Supervisor) Informers() []dcrcache.InformerInfo { return s.dcr.GetCache().Informers() }

// Running lists the controllers started, sorted by kind, namespace and name.
func (s *Supervisor) Running() []Running {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Running
	for k, e := range s.running {
		if e.started {
			out = append(out, Running{Kind: k.kind, Key: k.key, UID: e.obj.UID, Generation: e.obj.Generation, Controller: e.controller})
		}
	}
	slices.SortFunc(out, func(a, b Running) int {
		return strings.Compare(a.Controller, b.Controller)
	})
	return out
}

// controllerName is unique per kind, namespace and name, and valid for the dcr manager.
func (s *Supervisor) controllerName(k objectKey) string {
	name := strings.ToLower(string(k.kind))
	if s.opts.NamePrefix != "" {
		name = s.opts.NamePrefix + "." + name
	}
	if k.key.Namespace != "" {
		name += "." + k.key.Namespace
	}
	return name + "." + k.key.Name
}

type kindReconciler struct {
	s    *Supervisor
	kind Kind
}

func (r *kindReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	return r.s.reconcile(ctx, r.kind, req.NamespacedName)
}

func (s *Supervisor) reconcile(ctx context.Context, kind Kind, name types.NamespacedName) (reconcile.Result, error) {
	key := objectKey{kind: kind, key: name}
	src := newAPIObject(kind)
	err := s.deps.Client.Get(ctx, name, src)
	if client.IgnoreNotFound(err) != nil {
		return reconcile.Result{}, err
	}
	if err != nil || src.GetDeletionTimestamp() != nil {
		return reconcile.Result{}, s.remove(ctx, key)
	}
	obj, err := newObject(src, s.deps)
	if err != nil {
		// The CRD refuses a malformed targetRef: nothing a retry would fix.
		return reconcile.Result{}, reconcile.TerminalError(err)
	}

	if s.opts.Legacy.Active(obj.Target) {
		if err := s.remove(ctx, key); err != nil {
			return reconcile.Result{}, err
		}
		return reconcile.Result{}, s.setConditions(ctx, src, []metav1.Condition{{
			Type:    ipamv1alpha1.ConditionLegacyWriterActive,
			Status:  metav1.ConditionTrue,
			Reason:  "LegacyWriterEnabled",
			Message: fmt.Sprintf("the hard-coded writer of %s is enabled by its --*-support-enabled flag: nothing is started, so the two writers do not change the same field", obj.Target.GroupKind()),
		}})
	}

	if s.isCurrent(key, obj) {
		return reconcile.Result{}, nil
	}
	err = s.start(ctx, key, obj)
	switch {
	case isKindNotFound(err):
		condErr := s.setConditions(ctx, src, []metav1.Condition{{
			Type:    ipamv1alpha1.ConditionKindNotFound,
			Status:  metav1.ConditionTrue,
			Reason:  "KindNotServed",
			Message: fmt.Sprintf("the cluster does not serve a kind this object needs yet (the target %s of %s, or the kind it generates): %v", obj.Target.Kind, obj.Target.GroupVersion(), err),
		}})
		return reconcile.Result{RequeueAfter: s.retry}, condErr
	case err != nil:
		return reconcile.Result{}, err
	}
	return reconcile.Result{}, s.setConditions(ctx, src, nil)
}

// isCurrent is true when the controller of key was built from this very object and generation.
func (s *Supervisor) isCurrent(key objectKey, obj Object) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.running[key]
	return e != nil && e.started && e.obj.UID == obj.UID && e.obj.Generation == obj.Generation
}

// start builds the controller of obj and registers it, replacing the one of the previous
// generation, which keeps running when the build fails.
func (s *Supervisor) start(ctx context.Context, key objectKey, obj Object) error {
	// A kind the cluster does not serve (yet) makes a dcr controller wait for it, and a
	// replacement then waits for the same: ask first, so the object reports KindNotFound and
	// is tried again, instead of holding a worker.
	mapper := s.dcr.GetRESTMapper()
	if _, err := mapper.RESTMapping(obj.Target.GroupKind(), obj.Target.Version); err != nil {
		if r, ok := mapper.(apimeta.ResettableRESTMapper); ok {
			r.Reset() // as dcr's own sources do on a miss: the next try rediscovers
		}
		return fmt.Errorf("map %s: %w", obj.Target, err)
	}
	name := s.controllerName(key)
	b := dcrbuilder.ControllerManagedBy(s.dcr).Named(name).For(obj.Target)
	rec, err := s.factory(obj, b)
	if err != nil {
		if r, ok := mapper.(apimeta.ResettableRESTMapper); ok && isKindNotFound(err) {
			r.Reset() // a kind the object generates is not served: rediscover at the next try
		}
		return fmt.Errorf("build the reconciler of %s %s: %w", key.kind, key.key, err)
	}
	if err := b.AddOrReplace(rec); err != nil {
		return fmt.Errorf("start the controller of %s %s: %w", key.kind, key.key, err)
	}

	s.mu.Lock()
	previous := s.running[key]
	s.running[key] = &entry{obj: obj, controller: name, started: true, reconciler: rec}
	s.mu.Unlock()

	// An object deleted and created again while nobody was told: the previous object's outputs
	// are not the new one's.
	var errs []error
	if previous != nil && previous.obj.UID != obj.UID {
		errs = append(errs, s.cleanup(ctx, previous.obj, previous.reconciler))
	}
	if st, ok := rec.(Starter); ok {
		if err := st.Start(ctx, obj); err != nil {
			// Not current: the next reconcile of the object builds the controller again and starts it again.
			s.mu.Lock()
			s.running[key].obj.Generation = -1
			s.mu.Unlock()
			errs = append(errs, fmt.Errorf("start the controller of %s %s: %w", key.kind, key.key, err))
		}
	}
	return errors.Join(errs...)
}

// remove stops the controller of key, if any, and cleans up after it.
func (s *Supervisor) remove(ctx context.Context, key objectKey) error {
	s.mu.Lock()
	e := s.running[key]
	s.mu.Unlock()
	if e == nil {
		return nil
	}
	if e.started {
		if err := s.dcr.RemoveController(e.controller); err != nil {
			return fmt.Errorf("remove the controller of %s %s: %w", key.kind, key.key, err)
		}
		s.mu.Lock()
		e.started = false
		s.mu.Unlock()
	}
	if err := s.cleanup(ctx, e.obj, e.reconciler); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.running, key)
	s.mu.Unlock()
	return nil
}

// cleanup calls Cleanup of the reconciler, when it has one.
func (s *Supervisor) cleanup(ctx context.Context, obj Object, rec any) error {
	c, ok := rec.(Cleaner)
	if !ok {
		return nil
	}
	if err := c.Cleanup(ctx, obj); err != nil {
		return fmt.Errorf("clean up after %s %s: %w", obj.Kind, obj.Key, err)
	}
	return nil
}

// isKindNotFound is true when the cluster serves no resource for the target kind.
func isKindNotFound(err error) bool { return err != nil && apimeta.IsNoMatchError(err) }

// supervisorConditions are the condition types the Supervisor owns.
var supervisorConditions = []string{ipamv1alpha1.ConditionLegacyWriterActive, ipamv1alpha1.ConditionKindNotFound}

// setConditions makes the conditions the Supervisor owns exactly desired (none when it is
// nil), by server-side apply under its own field manager, and only when they differ from what the
// object holds, so a reconcile that changes nothing writes nothing.
func (s *Supervisor) setConditions(ctx context.Context, src client.Object, desired []metav1.Condition) error {
	current := conditionsOf(src)
	var owned []metav1.Condition
	for _, c := range current {
		if slices.Contains(supervisorConditions, c.Type) {
			owned = append(owned, c)
		}
	}
	if sameConditions(owned, desired) {
		return nil
	}
	now := metav1.Now()
	list := make([]any, 0, len(desired))
	for _, c := range desired {
		c.LastTransitionTime = now
		if prev := apimeta.FindStatusCondition(owned, c.Type); prev != nil && prev.Status == c.Status {
			c.LastTransitionTime = prev.LastTransitionTime
		}
		list = append(list, map[string]any{
			"type": c.Type, "status": string(c.Status), "reason": c.Reason, "message": c.Message,
			"lastTransitionTime": c.LastTransitionTime.UTC().Format(time.RFC3339),
			"observedGeneration": src.GetGeneration(),
		})
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": ipamv1alpha1.GroupVersion.String(),
		"kind":       string(kindOf(src)),
		"metadata":   map[string]any{"name": src.GetName()},
		"status":     map[string]any{"conditions": list},
	}}
	if ns := src.GetNamespace(); ns != "" {
		_ = unstructured.SetNestedField(u.Object, ns, "metadata", "namespace")
	}
	err := s.deps.Client.SubResource("status").Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(conditionsManager), client.ForceOwnership)
	if err != nil {
		return client.IgnoreNotFound(fmt.Errorf("set the conditions of %s %s: %w", kindOf(src), client.ObjectKeyFromObject(src), err))
	}
	return nil
}

// sameConditions compares what the Supervisor decides: type, status, reason and message.
func sameConditions(a, b []metav1.Condition) bool {
	if len(a) != len(b) {
		return false
	}
	for _, x := range a {
		y := apimeta.FindStatusCondition(b, x.Type)
		if y == nil || y.Status != x.Status || y.Reason != x.Reason || y.Message != x.Message {
			return false
		}
	}
	return true
}

func newAPIObject(kind Kind) client.Object {
	switch kind {
	case KindAllowListPatch:
		return &ipamv1alpha1.AllowListPatch{}
	case KindClusterAllowListPatch:
		return &ipamv1alpha1.ClusterAllowListPatch{}
	case KindAllowListGenerate:
		return &ipamv1alpha1.AllowListGenerate{}
	default:
		return &ipamv1alpha1.ClusterAllowListGenerate{}
	}
}

func kindOf(o client.Object) Kind {
	switch o.(type) {
	case *ipamv1alpha1.AllowListPatch:
		return KindAllowListPatch
	case *ipamv1alpha1.ClusterAllowListPatch:
		return KindClusterAllowListPatch
	case *ipamv1alpha1.AllowListGenerate:
		return KindAllowListGenerate
	default:
		return KindClusterAllowListGenerate
	}
}

func conditionsOf(o client.Object) []metav1.Condition {
	switch o := o.(type) {
	case *ipamv1alpha1.AllowListPatch:
		return o.Status.Conditions
	case *ipamv1alpha1.ClusterAllowListPatch:
		return o.Status.Conditions
	case *ipamv1alpha1.AllowListGenerate:
		return o.Status.Conditions
	case *ipamv1alpha1.ClusterAllowListGenerate:
		return o.Status.Conditions
	}
	return nil
}
