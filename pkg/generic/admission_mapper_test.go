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
