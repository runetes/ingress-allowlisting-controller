package generic

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/runetes/ingress-allowlisting-controller/pkg/resolvers"
)

// CIDRSource is what the patch and generate controllers know about CIDRs: it answers findAllCIDRS
// (it is the template.Resolver), tells which targets a CIDRs or ClusterCIDRs object concerns, and
// forgets the metric series of a target that is gone.
type CIDRSource struct {
	// Resolver reads the CIDRs and ClusterCIDRs objects a target names in its annotations, and
	// reports the missing ones as an Event and as the missing_cidrs series, as the hard-coded
	// writers do.
	Resolver *resolvers.CidrResolver
}

// memo is what one reconcile resolved: a target's groups are read, reported and counted once,
// however many expressions call findAllCIDRS for it.
type memo struct {
	mu     sync.Mutex
	cache  *resolvers.ResolutionCache
	groups map[string]memoEntry
}

type memoEntry struct {
	groups   [][]string
	reported bool // the Event and the series of a missing group are done
}

type (
	memoKey  struct{}
	quietKey struct{}
)

// withMemo returns a context under which CIDRSource.FindAllCIDRs resolves each target once.
func withMemo(ctx context.Context) context.Context {
	return context.WithValue(ctx, memoKey{}, &memo{cache: resolvers.NewResolutionCache(), groups: map[string]memoEntry{}})
}

// quietly returns a context under which findAllCIDRS has no side effects: the controller has not
// yet decided to act on the target (its `match` and `when` are being evaluated), so a missing group
// of a target it leaves alone must not be reported. Report does it once the controller acts.
func quietly(ctx context.Context) context.Context { return context.WithValue(ctx, quietKey{}, true) }

// Report emits the Event and the series for the missing groups of target, which the controller
// acts on. It is done once per reconcile, however many expressions ask for the groups.
func (c CIDRSource) Report(ctx context.Context, target *unstructured.Unstructured) error {
	_, err := c.find(context.WithValue(ctx, quietKey{}, false), target)
	return err
}

// FindAllCIDRs implements template.Resolver.
func (c CIDRSource) FindAllCIDRs(ctx context.Context, self map[string]any) ([][]string, error) {
	return c.find(ctx, &unstructured.Unstructured{Object: self})
}

func (c CIDRSource) find(ctx context.Context, target *unstructured.Unstructured) ([][]string, error) {
	quiet, _ := ctx.Value(quietKey{}).(bool)
	report := !quiet
	m, _ := ctx.Value(memoKey{}).(*memo)
	if m == nil {
		return c.Resolver.FindGroups(ctx, target, nil, report)
	}
	key := fmt.Sprintf("%s/%s/%s/%s", target.GetAPIVersion(), target.GetKind(), target.GetNamespace(), target.GetName())
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.groups[key]; ok && (e.reported || !report) {
		return e.groups, nil
	}
	groups, err := c.Resolver.FindGroups(ctx, target, m.cache, report)
	if err != nil {
		return nil, err
	}
	m.groups[key] = memoEntry{groups: groups, reported: report}
	return groups, nil
}

// Forget removes the missing_cidrs series of a target that is gone or no longer acted on.
func (c CIDRSource) Forget(namespace, kind, name string) {
	resolvers.ForgetObject(namespace, kind, name)
}

// References tells whether target names the CIDRs object (clustered false: a CIDRs of the
// target's namespace) or the ClusterCIDRs object called name in its annotations.
func (c CIDRSource) References(target *unstructured.Unstructured, clustered bool, name string) bool {
	annotation := c.Resolver.Annotation()
	if clustered {
		annotation = c.Resolver.ClusterAnnotation()
	}
	value, ok := target.GetAnnotations()[annotation]
	if !ok {
		return false
	}
	for _, group := range strings.Split(value, ",") {
		if strings.TrimSpace(group) == name {
			return true
		}
	}
	return false
}
