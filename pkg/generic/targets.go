package generic

import (
	"context"
	"sync"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"

	dcrclient "github.com/runetes/dynamic-controller-runtime/pkg/client"
	dcrhandler "github.com/runetes/dynamic-controller-runtime/pkg/handler"
	dcrreconcile "github.com/runetes/dynamic-controller-runtime/pkg/reconcile"
	log "github.com/runetes/go-log-toolkit"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
)

// targetSet is what the patch and the generate controller share about the objects they act on: the
// kind they are, which of them an object selects, and the CIDRs objects that concern them.
type targetSet struct {
	obj      Object
	cidrs    CIDRSource
	selector labels.Selector
	// selectorErr is the error of spec.targetRef.selector, reported as Invalid at each reconcile.
	selectorErr error

	// fallback lists the targets the object already acts on, from its own state: what a change of a
	// CIDRs object reconciles when the targets cannot be listed. Optional.
	fallback func() []dcrreconcile.Request

	mapMu   sync.Mutex
	mapping *apimeta.RESTMapping
}

// listBackoff is how a failed list of targets is tried again before the fallback.
var listBackoff = wait.Backoff{Duration: 100 * time.Millisecond, Factor: 2, Steps: 4}

func newTargetSet(obj Object, cidrs CIDRSource) *targetSet {
	t := &targetSet{obj: obj, cidrs: cidrs}
	t.selector, t.selectorErr = labelSelectorOf(obj.Targeting.TargetRef)
	return t
}

// labelSelectorOf is the selector of a targetRef. Without one every object of the kind is a
// candidate: LabelSelectorAsSelector(nil) is labels.Nothing(), which selects none.
func labelSelectorOf(ref ipamv1alpha1.TargetRef) (labels.Selector, error) {
	if ref.Selector == nil {
		return labels.Everything(), nil
	}
	return metav1.LabelSelectorAsSelector(ref.Selector)
}

// informerSelector is the label selector the API server applies to the informer of the targets, nil
// when the targetRef selects every object. An invalid selector is an error, which refuses the
// controller: reading it as "no filter" would watch every object of the kind. Neither labels.Everything() nor labels.Nothing() is returned: both
// stringify to empty, which dcr reads as no selector.
func informerSelector(ref ipamv1alpha1.TargetRef) (labels.Selector, error) {
	sel, err := labelSelectorOf(ref)
	if err != nil {
		return nil, err
	}
	if sel.Empty() || sel.String() == "" {
		return nil, nil
	}
	return sel, nil
}

// mapCIDRs maps a change of a CIDRs (clustered false) or ClusterCIDRs object to the targets that
// name it in their allowlist annotations.
func (t *targetSet) mapCIDRs(clustered bool) dcrhandler.MapFunc {
	return func(ctx context.Context, o dcrclient.Object) []dcrreconcile.Request {
		mapping, err := t.resolveMapping()
		if err != nil {
			return nil
		}
		ns := t.scopeNamespace()
		if !clustered {
			switch {
			case ns == "":
				ns = o.GetNamespace()
			case ns != o.GetNamespace():
				return nil // a CIDRs object of another namespace: not read by this object's targets
			}
		}
		opts := metav1.ListOptions{LabelSelector: t.selector.String()}
		var list *unstructured.UnstructuredList
		err = retry.OnError(listBackoff, func(error) bool { return ctx.Err() == nil }, func() error {
			var err error
			list, err = t.resource(mapping, ns).List(ctx, opts)
			return err
		})
		if err != nil {
			// A map function cannot fail, and a change dropped here would leave a target with a
			// stale allowlist. The targets the object already acts on are the ones at risk, and
			// they are known without the API: reconcile them all.
			var known []dcrreconcile.Request
			if t.fallback != nil {
				known = t.fallback()
			}
			log.DefaultLogger.WithContext(ctx).Errorf("%s %s: listing %s after the change of %s failed (%v): reconciling the %d targets it acts on",
				t.obj.Kind, t.obj.Key, t.obj.Target.Kind, o.GetName(), err, len(known))
			return known
		}
		var requests []dcrreconcile.Request
		for i := range list.Items {
			target := &list.Items[i]
			if !clustered && target.GetNamespace() != o.GetNamespace() {
				continue
			}
			if t.cidrs.References(target, clustered, o.GetName()) {
				requests = append(requests, dcrreconcile.Request{NamespacedName: types.NamespacedName{Namespace: target.GetNamespace(), Name: target.GetName()}})
			}
		}
		return requests
	}
}

// scopeNamespace is the namespace the object acts in: its own for the namespaced kinds, every one
// ("") for the cluster kinds.
func (t *targetSet) scopeNamespace() string {
	if t.obj.Kind.Namespaced() {
		return t.obj.Key.Namespace
	}
	return ""
}

func (t *targetSet) resolveMapping() (*apimeta.RESTMapping, error) {
	t.mapMu.Lock()
	defer t.mapMu.Unlock()
	if t.mapping != nil {
		return t.mapping, nil
	}
	m, err := t.obj.Deps.Mapper.RESTMapping(t.obj.Target.GroupKind(), t.obj.Target.Version)
	if err != nil {
		return nil, err
	}
	t.mapping = m
	return m, nil
}

// resource is the client of the targets in namespace ns (ignored for a cluster-scoped kind).
func (t *targetSet) resource(m *apimeta.RESTMapping, ns string) dynamic.ResourceInterface {
	return resourceOf(t.obj.Deps.Dynamic, m, ns)
}

func resourceOf(dyn dynamic.Interface, m *apimeta.RESTMapping, ns string) dynamic.ResourceInterface {
	res := dyn.Resource(m.Resource)
	if m.Scope.Name() == apimeta.RESTScopeNameNamespace {
		return res.Namespace(ns)
	}
	return res
}

// selects is true when the target is selected by the label selector.
func (t *targetSet) selects(target *unstructured.Unstructured) bool {
	return t.selector.Matches(labels.Set(target.GetLabels()))
}
