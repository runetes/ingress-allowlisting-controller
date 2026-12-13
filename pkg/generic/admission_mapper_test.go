package generic_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

// countingMapper is a REST mapper whose discovery never ends, and counts how often it was started.
type countingMapper struct {
	apimeta.RESTMapper
	release chan struct{}
	started *atomic.Int32
}

func (c countingMapper) RESTMapping(schema.GroupKind, ...string) (*apimeta.RESTMapping, error) {
	c.started.Add(1)
	<-c.release
	return nil, fmt.Errorf("released")
}

func hangingMappers(t *testing.T) (countingMapper, *atomic.Int32) {
	t.Helper()
	m := countingMapper{release: make(chan struct{}), started: &atomic.Int32{}}
	t.Cleanup(func() { close(m.release) })
	return m, m.started
}

// TestBoundedMapperStartsOneDiscoveryPerKind verifies many lookups of one unknown kind, from one
// admission or several, start one discovery, and every caller gives up at its own deadline.
func TestBoundedMapperStartsOneDiscoveryPerKind(t *testing.T) {
	inner, started := hangingMappers(t)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	mapper := generic.NewBoundedMapperForTest(ctx, inner)

	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := mapper.RESTMapping(schema.GroupKind{Group: "example.com", Kind: "Widget"}, "v1")
			assert.ErrorIs(t, err, context.DeadlineExceeded)
		}()
	}
	wg.Wait()

	assert.EqualValues(t, 1, started.Load())
}

// TestBoundedMapperStartsNothingOnceTheDeadlineIsOver verifies an admission whose time is up asks no
// more of the API server.
func TestBoundedMapperStartsNothingOnceTheDeadlineIsOver(t *testing.T) {
	inner, started := hangingMappers(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := generic.NewBoundedMapperForTest(ctx, inner).RESTMapping(schema.GroupKind{Kind: "Widget"}, "v1")

	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, started.Load())
}

// TestBoundedMapperCapsTheDiscoveriesInFlight verifies kinds named in bulk cannot start an unbounded
// number of discoveries that outlive the admission.
func TestBoundedMapperCapsTheDiscoveriesInFlight(t *testing.T) {
	inner, started := hangingMappers(t)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	mapper := generic.NewBoundedMapperForTest(ctx, inner)

	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = mapper.RESTMapping(schema.GroupKind{Kind: fmt.Sprintf("Kind%d", i)}, "v1")
		}()
	}
	wg.Wait()

	assert.LessOrEqual(t, started.Load(), int32(8))
	assert.Positive(t, started.Load())
}

// TestBoundedMapperLeavesRoomForOtherAdmissions verifies one admission cannot fill the cap that all
// admissions share: it starts a few discoveries, and another admission still gets its own.
func TestBoundedMapperLeavesRoomForOtherAdmissions(t *testing.T) {
	inner, started := hangingMappers(t)
	mapperOf := generic.NewBoundedMapperFactoryForTest(inner)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	greedy := mapperOf(ctx)

	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = greedy.RESTMapping(schema.GroupKind{Kind: fmt.Sprintf("Greedy%d", i)}, "v1")
		}()
	}
	wg.Wait()
	assert.EqualValues(t, 2, started.Load(), "one admission starts at most two discoveries")

	other, cancelOther := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelOther()
	_, err := mapperOf(other).RESTMapping(schema.GroupKind{Kind: "Modest"}, "v1")

	require.ErrorIs(t, err, context.DeadlineExceeded, "not refused for want of a slot")
	assert.EqualValues(t, 3, started.Load())
}

// panickingMapper panics at each lookup, and counts them.
type panickingMapper struct {
	apimeta.RESTMapper
	started *atomic.Int32
}

func (p panickingMapper) RESTMapping(schema.GroupKind, ...string) (*apimeta.RESTMapping, error) {
	p.started.Add(1)
	panic("discovery blew up")
}

// TestBoundedMapperSurvivesAPanickingDiscovery verifies a mapper that panics is an error for its
// callers, and leaves neither its kind stuck in flight nor its slot used.
func TestBoundedMapperSurvivesAPanickingDiscovery(t *testing.T) {
	started := &atomic.Int32{}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	mapper := generic.NewBoundedMapperForTest(ctx, panickingMapper{started: started})
	gk := schema.GroupKind{Kind: "Widget"}

	for range 4 { // more than the slots of an admission: they must be given back
		_, err := mapper.RESTMapping(gk, "v1")
		require.ErrorContains(t, err, "discovery blew up")
	}

	assert.EqualValues(t, 4, started.Load(), "each lookup started a discovery: nothing stayed in flight")
}

// TestValidatorWithoutATimeoutUsesTheDefault verifies a zero DryRunTimeout is not a deadline that is
// over at once.
func TestValidatorWithoutATimeoutUsesTheDefault(t *testing.T) {
	v := deadlineValidator(t, generic.ValidatorConfig{})

	warnings, err := v.Validate(context.Background(), decodeObject(t, `
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListPatch
metadata: {name: ok, namespace: ns}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  match: size(.cidrs) > 0
  patch: {metadata: {labels: {a: '"b"'}}}`))

	require.NoError(t, err)
	assert.Empty(t, warnings)
}
