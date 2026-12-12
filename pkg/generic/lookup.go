package generic

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	dcrreconcile "github.com/runetes/dynamic-controller-runtime/pkg/reconcile"

	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

// NamespaceLabelsTTL is how long the labels of a namespace are reused: lookup("v1", "Namespace", ...)
// (and so gatewayHostnames, for an allowedRoutes namespace selector) reads a namespace at most this
// often. Removing a label takes effect at the next reconcile of the target after it, as with the
// hard-coded HTTPRoute controller.
const NamespaceLabelsTTL = 10 * time.Minute

// LookupCache keeps the namespaces lookup() read, shared by the reconcilers of a controller.
type LookupCache struct {
	ttl     time.Duration
	now     func() time.Time
	mu      sync.Mutex
	entries map[string]cachedNamespace
}

type cachedNamespace struct {
	object  map[string]any
	expires time.Time
}

// NewLookupCache returns a cache that keeps a namespace for NamespaceLabelsTTL.
func NewLookupCache() *LookupCache { return NewLookupCacheWithTTL(NamespaceLabelsTTL) }

// NewLookupCacheWithTTL returns a cache that keeps a namespace for ttl (NamespaceLabelsTTL when
// zero). It is also how often a target whose expressions called lookup() is reconciled again.
func NewLookupCacheWithTTL(ttl time.Duration) *LookupCache {
	if ttl <= 0 {
		ttl = NamespaceLabelsTTL
	}
	return &LookupCache{ttl: ttl, now: time.Now, entries: map[string]cachedNamespace{}}
}

// resyncInterval is how often a target that reads other objects is reconciled again: they are not
// watched, so this bounds how long a change of them (a namespace label, a GatewayClass, a Gateway)
// goes unseen. A little over the TTL, so that the namespace the next reconcile reads has expired.
func (c *LookupCache) resyncInterval() time.Duration {
	ttl := NamespaceLabelsTTL
	if c != nil {
		ttl = c.ttl
	}
	return ttl + ttl/10
}

// withLookup returns a context under which expressions can call lookup(...): it reads the object
// from the cluster, once per reconcile for the same object. The cache may be nil.
//
// The expressions come from users and the read uses the controller's credentials, so it is
// restricted: a kind in deniedLookups is never read, and an object of a namespaced AllowListPatch
// or AllowListGenerate can read namespaced objects of its own namespace only (cluster-scoped objects
// such as a GatewayClass or a Namespace, and the cluster kinds, are not restricted otherwise).
//
// Nothing watches what lookup() reads, so a reconcile that read something asks to be run again
// after the resync interval of the cache: see resync.
func withLookup(ctx context.Context, obj Object, cache *LookupCache) (context.Context, *clusterLookup) {
	l := &clusterLookup{deps: obj.Deps, cache: cache, memo: map[string]lookedUp{}}
	if obj.Kind.Namespaced() {
		l.ownNamespace, l.restricted = obj.Key.Namespace, true
	}
	return template.WithLookup(ctx, l), l
}

// resync makes a reconcile that called lookup() run again after the resync interval, whatever else it
// asks for, so that the staleness of what it read is bounded. A failed reconcile is retried anyway.
func (l *clusterLookup) resync(res dcrreconcile.Result, err error) dcrreconcile.Result {
	l.mu.Lock()
	used := l.used
	l.mu.Unlock()
	if err != nil || !used {
		return res
	}
	if d := l.cache.resyncInterval(); res.RequeueAfter == 0 || res.RequeueAfter > d {
		res.RequeueAfter = d
	}
	return res
}

// deniedLookups are the kinds lookup() never reads, whoever asks: they hold credentials.
var deniedLookups = []schema.GroupKind{{Kind: "Secret"}}

type lookedUp struct {
	object map[string]any
	err    error
}

// clusterLookup is the template.Lookuper of one reconcile.
type clusterLookup struct {
	deps  Deps
	cache *LookupCache
	// restricted is true for the namespaced kinds, which read their own namespace only.
	restricted   bool
	ownNamespace string

	mu   sync.Mutex
	memo map[string]lookedUp
	used bool
}

// Lookup reads one object with a Get. A kind the cluster does not serve is an error, an absent
// object is nil.
func (l *clusterLookup) Lookup(ctx context.Context, apiVersion, kind, namespace, name string) (map[string]any, error) {
	key := strings.Join([]string{apiVersion, kind, namespace, name}, "|")
	l.mu.Lock()
	defer l.mu.Unlock()
	l.used = true
	if got, ok := l.memo[key]; ok {
		return got.object, got.err
	}
	obj, err := l.get(ctx, apiVersion, kind, namespace, name)
	l.memo[key] = lookedUp{object: obj, err: err}
	return obj, err
}

func (l *clusterLookup) get(ctx context.Context, apiVersion, kind, namespace, name string) (map[string]any, error) {
	if name == "" {
		return nil, nil // nothing is called ""; a Get would be refused
	}
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return nil, fmt.Errorf("apiVersion %q: %w", apiVersion, err)
	}
	gk := schema.GroupKind{Group: gv.Group, Kind: kind}
	if slices.Contains(deniedLookups, gk) {
		return nil, fmt.Errorf("%s objects cannot be looked up: they hold credentials", gk)
	}
	isNamespace := gv.Group == "" && kind == "Namespace"
	if isNamespace && l.cache != nil {
		if obj, ok := l.cache.get(name); ok {
			return obj, nil
		}
	}
	mapping, err := l.deps.Mapper.RESTMapping(gk, gv.Version)
	if err != nil {
		return nil, err
	}
	if l.restricted && mapping.Scope.Name() == apimeta.RESTScopeNameNamespace && namespace != l.ownNamespace {
		return nil, fmt.Errorf("a namespaced object reads objects of its own namespace (%q) only, not %q: use the cluster kind", l.ownNamespace, namespace)
	}
	got, err := resourceOf(l.deps.Dynamic, mapping, namespace).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, err
	}
	if isNamespace && l.cache != nil {
		l.cache.put(name, got.Object)
	}
	return got.Object, nil
}

func (c *LookupCache) get(namespace string) (map[string]any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[namespace]
	if !ok || !c.now().Before(e.expires) {
		return nil, false
	}
	return e.object, true
}

func (c *LookupCache) put(namespace string, object map[string]any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[namespace] = cachedNamespace{object: object, expires: c.now().Add(c.ttl)}
}
