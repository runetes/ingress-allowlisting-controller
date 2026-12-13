package generic

import (
	"fmt"

	ctrl "sigs.k8s.io/controller-runtime"

	dcrbuilder "github.com/runetes/dynamic-controller-runtime/pkg/builder"
	dcrreconcile "github.com/runetes/dynamic-controller-runtime/pkg/reconcile"

	"github.com/runetes/ingress-allowlisting-controller/pkg/resolvers"
	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

// DefaultCELCostLimit is the cost an expression of a patch or generate object may reach when
// Options.CELCostLimit is not set: a few thousand CIDRs through a handful of list functions.
const DefaultCELCostLimit uint64 = 1_000_000

// Router is a Factory that sends each object to the factory of its family: the patch kinds to
// Patch, the generate kinds to Generate.
func Router(patch, generate Factory) Factory {
	return func(obj Object, b *dcrbuilder.Builder) (dcrreconcile.Reconciler, error) {
		if obj.Kind.IsPatch() {
			return patch(obj, b)
		}
		return generate(obj, b)
	}
}

// defaultFactory is the Factory of a controller built by Setup: the patch controller for the patch
// kinds, the generate controller for the generate kinds.
func defaultFactory(mgr ctrl.Manager, opts Options) (Factory, error) {
	engine, cidrs, prefix, err := newEngine(mgr, opts)
	if err != nil {
		return nil, err
	}
	lookups := NewLookupCacheWithRetry(opts.LookupTTL, opts.LookupMissingRetry)
	patch := NewPatchFactory(PatchConfig{Engine: engine, CIDRs: cidrs, MaxTracked: opts.MaxTracked, Lookups: lookups})
	generate := NewGenerateFactory(GenerateConfig{
		Engine: engine, CIDRs: cidrs, MaxTracked: opts.MaxTracked, Lookups: lookups,
		AnnotationPrefix: prefix, ManagedBy: ManagedByValue(opts.NamePrefix),
	})
	return Router(patch, generate), nil
}

// newEngine builds the template engine the controllers and the admission webhook share: the same
// CEL environment and cost limit, so what the webhook admits is what the controllers evaluate. It
// returns the CIDR source behind findAllCIDRS and the annotation prefix in force.
func newEngine(mgr ctrl.Manager, opts Options) (*template.Engine, CIDRSource, string, error) {
	prefix := opts.AnnotationPrefix
	if prefix == "" {
		prefix = resolvers.DefaultPrefix
	}
	limit := opts.CELCostLimit
	if limit == 0 {
		limit = DefaultCELCostLimit
	}
	cidrs := CIDRSource{Resolver: &resolvers.CidrResolver{
		Client:           mgr.GetClient(),
		AnnotationPrefix: prefix,
		Recorder:         mgr.GetEventRecorder("ingress-allowlisting-controller"),
	}}
	engine, err := template.New(template.Config{Resolver: cidrs, CostLimit: limit})
	if err != nil {
		return nil, CIDRSource{}, "", fmt.Errorf("generic: build the template engine: %w", err)
	}
	return engine, cidrs, prefix, nil
}

// ManagedByValue is the app.kubernetes.io/managed-by value of the objects a controller instance
// creates, for the given name prefix: the one the hard-coded writers use, so that an object a writer
// created is recognised as ours.
func ManagedByValue(namePrefix string) string {
	if namePrefix != "" {
		return namePrefix + "-ingress-allowlisting-controller"
	}
	return "ingress-allowlisting-controller"
}
