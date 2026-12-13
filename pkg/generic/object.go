// Package generic runs the controllers of the AllowListPatch, ClusterAllowListPatch,
// AllowListGenerate and ClusterAllowListGenerate kinds.
//
// The Supervisor watches the four kinds through controller-runtime and starts one
// dynamic-controller-runtime (dcr) controller per object, watching the kind the object targets.
// The reconciler of that controller, which patches or generates, is not here: it is the Factory
// the patch and generate controllers provide. This package owns the life of the controllers:
// start, replacement when the spec changes, removal when the object is deleted.
package generic

import (
	"context"
	"errors"
	"fmt"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dcrbuilder "github.com/runetes/dynamic-controller-runtime/pkg/builder"
	dcrreconcile "github.com/runetes/dynamic-controller-runtime/pkg/reconcile"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
)

// Kind is one of the four kinds the Supervisor watches.
type Kind string

const (
	KindAllowListPatch           Kind = "AllowListPatch"
	KindClusterAllowListPatch    Kind = "ClusterAllowListPatch"
	KindAllowListGenerate        Kind = "AllowListGenerate"
	KindClusterAllowListGenerate Kind = "ClusterAllowListGenerate"
)

// Kinds lists the four kinds.
var Kinds = []Kind{KindAllowListPatch, KindClusterAllowListPatch, KindAllowListGenerate, KindClusterAllowListGenerate}

// Resources are the resource names of the four kinds in ipam.runetes.dev, in the order of Kinds.
var Resources = []string{"allowlistpatches", "clusterallowlistpatches", "allowlistgenerates", "clusterallowlistgenerates"}

// IsPatch is true for the kinds that change existing objects, false for the ones that create.
func (k Kind) IsPatch() bool { return k == KindAllowListPatch || k == KindClusterAllowListPatch }

// Namespaced is true for the kinds that live in a namespace and act only in it.
func (k Kind) Namespaced() bool { return k == KindAllowListPatch || k == KindAllowListGenerate }

// Deps are the clients every reconciler uses. The controller builds them once; dcr ships none
// on purpose (it only watches metadata).
type Deps struct {
	// Dynamic reads and writes the targets and the generated objects, of any kind.
	Dynamic dynamic.Interface
	// Events records the Events about the objects the controller acts on.
	Events events.EventRecorder
	// Client reads and writes the patch and generate objects themselves (status included).
	Client client.Client
	// Mapper maps the target kind to its resource and scope. It rediscovers on a miss, so a CRD
	// installed after the start is found.
	Mapper apimeta.RESTMapper
}

// Object is everything a reconciler is configured with: one snapshot of one patch or generate
// object, at one generation. The snapshot never changes: when the spec changes the Supervisor
// builds a new Reconciler from a new Object and replaces the controller, so a reconciler needs no
// lock around its configuration.
type Object struct {
	// Kind is the kind of the patch or generate object.
	Kind Kind
	// Key is its name and, for the namespaced kinds, its namespace.
	Key types.NamespacedName
	// UID tells it apart from a later object of the same name.
	UID types.UID
	// Generation is the metadata.generation the snapshot was taken at.
	Generation int64
	// Target is the kind of the objects it acts on (spec.targetRef). The dcr controller watches it
	// and calls Reconcile with the name of a target.
	Target schema.GroupVersionKind
	// Targeting is spec.targetRef, match and when.
	Targeting ipamv1alpha1.AllowListTargeting
	// Patch is the spec of a patch kind, nil for a generate kind.
	Patch *ipamv1alpha1.AllowListPatchSpec
	// Generate is the spec of a generate kind, nil for a patch kind. Its Namespace is what the user
	// wrote; for AllowListGenerate, which writes in its own namespace, a value is refused.
	Generate *ipamv1alpha1.ClusterAllowListGenerateSpec
	// Source is a copy of the API object as read, status included: the patched or generated
	// objects the previous controller recorded are in it. Treat it as read only.
	Source client.Object
	// Deps are the clients to use.
	Deps Deps
}

// Factory builds the reconciler of one object. It is what the patch controller (Kind.IsPatch) and
// the generate controller provide.
//
// b is already set to watch obj.Target and to reconcile it (For); the factory adds what else the
// reconciler listens to (Owns for the generated objects, Watches for the CIDRs objects) and
// returns the reconciler, whose Reconcile receives the name of one target. It must not call
// Complete, Build or AddOrReplace, nor start anything: the Supervisor registers the controller,
// and a factory error leaves the previous controller of the object running. The Reconciler may
// implement Cleaner.
type Factory func(obj Object, b *dcrbuilder.Builder) (dcrreconcile.Reconciler, error)

// Cleaner is implemented by a Reconciler that has something to remove when its object goes. The
// Supervisor calls it once the controller of the object has stopped, so no Reconcile runs any
// more, when the object is deleted, or when the object was deleted and created again while the
// controller was not told. The objects are not held by a finalizer: Cleanup gets the Object as
// last seen (Source holds the status the previous reconcile wrote) and may be called again after
// an error. It must be idempotent.
type Cleaner interface {
	Cleanup(ctx context.Context, obj Object) error
}

// Starter is implemented by a Reconciler that has something to do once, when its controller starts
// (the generate controller's orphan cleanup). The Supervisor calls Start right after the controller
// of the object is registered, in the reconcile of the object, so an error is retried: the next
// reconcile of the object builds the controller again and calls Start again.
type Starter interface {
	Start(ctx context.Context, obj Object) error
}

// StubFactory is the factory of a controller that does nothing yet: its reconciler accepts every
// request.
func StubFactory(Object, *dcrbuilder.Builder) (dcrreconcile.Reconciler, error) {
	return dcrreconcile.Func(func(context.Context, dcrreconcile.Request) (dcrreconcile.Result, error) {
		return dcrreconcile.Result{}, nil
	}), nil
}

// LegacyWriters says which kinds a hard-coded writer is enabled for, through its
// --*-support-enabled flag. A patch or generate object for such a kind is not started, because
// both writers would change the same field.
type LegacyWriters struct {
	Ingress, Gateway, NetworkPolicy, Service, HTTPRoute bool
}

// Active reports whether a legacy writer writes to gvk.
func (l LegacyWriters) Active(gvk schema.GroupVersionKind) bool {
	switch gvk.GroupKind() {
	case schema.GroupKind{Group: "networking.k8s.io", Kind: "Ingress"}:
		return l.Ingress
	case schema.GroupKind{Group: "networking.k8s.io", Kind: "NetworkPolicy"}:
		return l.NetworkPolicy
	case schema.GroupKind{Kind: "Service"}:
		return l.Service
	case schema.GroupKind{Group: "gateway.networking.k8s.io", Kind: "Gateway"}:
		return l.Gateway
	case schema.GroupKind{Group: "gateway.networking.k8s.io", Kind: "HTTPRoute"}:
		return l.HTTPRoute
	}
	return false
}

// errNotOurKind is the error of an object that is none of the four kinds.
var errNotOurKind = errors.New("generic: not one of the four allowlist patch and generate kinds")

// newObject takes the snapshot of an API object of one of the four kinds.
func newObject(src client.Object, deps Deps) (Object, error) {
	obj := Object{
		Key:        client.ObjectKeyFromObject(src),
		UID:        src.GetUID(),
		Generation: src.GetGeneration(),
		Source:     src.DeepCopyObject().(client.Object),
		Deps:       deps,
	}
	switch o := obj.Source.(type) {
	case *ipamv1alpha1.AllowListPatch:
		obj.Kind, obj.Targeting, obj.Patch = KindAllowListPatch, o.Spec.AllowListTargeting, &o.Spec
	case *ipamv1alpha1.ClusterAllowListPatch:
		obj.Kind, obj.Targeting, obj.Patch = KindClusterAllowListPatch, o.Spec.AllowListTargeting, &o.Spec
	case *ipamv1alpha1.AllowListGenerate:
		obj.Kind, obj.Targeting = KindAllowListGenerate, o.Spec.AllowListTargeting
		obj.Generate = &ipamv1alpha1.ClusterAllowListGenerateSpec{AllowListGenerateCommon: o.Spec.AllowListGenerateCommon, Namespace: o.Spec.Namespace}
	case *ipamv1alpha1.ClusterAllowListGenerate:
		obj.Kind, obj.Targeting, obj.Generate = KindClusterAllowListGenerate, o.Spec.AllowListTargeting, &o.Spec
	default:
		return Object{}, fmt.Errorf("%w: %T", errNotOurKind, src)
	}
	gv, err := schema.ParseGroupVersion(obj.Targeting.TargetRef.APIVersion)
	if err != nil {
		return Object{}, fmt.Errorf("generic: spec.targetRef.apiVersion: %w", err)
	}
	obj.Target = gv.WithKind(obj.Targeting.TargetRef.Kind)
	return obj, nil
}
