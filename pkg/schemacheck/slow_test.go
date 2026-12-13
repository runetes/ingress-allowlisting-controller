package schemacheck_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runetes/ingress-allowlisting-controller/pkg/schemacheck"
)

// TestLoaderGivesUpAtTheDeadlineOfTheCaller verifies a slow API server delays an admission until its
// own deadline, not until the server answers: the call to the server is not tied to the caller.
func TestLoaderGivesUpAtTheDeadlineOfTheCaller(t *testing.T) {
	api := &fakeAPI{docs: map[string]string{"apis/example.com/v1": widgetDoc}, gate: make(chan struct{})}
	l := schemacheck.NewLoader(api, time.Minute)
	t.Cleanup(func() { close(api.gate) })

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	s, err := l.Schema(ctx, widget)

	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Nil(t, s)
	assert.Less(t, time.Since(start), 2*time.Second)
}

// TestLoaderAsksASlowServerOnce verifies the admissions that arrive while the API server is slow
// wait for the same request, each up to its own deadline, and are served by it once it answers.
func TestLoaderAsksASlowServerOnce(t *testing.T) {
	api := &fakeAPI{docs: map[string]string{"apis/example.com/v1": widgetDoc}, gate: make(chan struct{})}
	l := schemacheck.NewLoader(api, time.Minute)

	var wg sync.WaitGroup
	results := make([]error, 5)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, results[i] = l.Schema(ctx, widget)
		}()
	}
	// The waiters are parked on the one request; the server answers.
	require.Eventually(t, func() bool { return api.pathsCalls.Load() == 1 }, 2*time.Second, 5*time.Millisecond)
	close(api.gate)
	wg.Wait()

	for _, err := range results {
		assert.NoError(t, err)
	}
	assert.EqualValues(t, 1, api.pathsCalls.Load(), "one listing for all of them")
}

// TestLoaderDoesNotAskAFailingServerAgainAtOnce verifies a failed listing is remembered for a
// moment, so a server that is down is not asked by every admission.
func TestLoaderDoesNotAskAFailingServerAgainAtOnce(t *testing.T) {
	api := &fakeAPI{err: errors.New("connection refused")}
	l := schemacheck.NewLoader(api, time.Minute)

	for range 4 {
		_, err := l.Schema(context.Background(), widget)
		require.Error(t, err)
	}

	assert.EqualValues(t, 1, api.pathsCalls.Load())
}

// TestLoaderServesTheLastDocumentsWhenTheServerStopsAnswering verifies a listing that fails after one
// succeeded keeps serving the last one: the documents did not vanish.
func TestLoaderServesTheLastDocumentsWhenTheServerStopsAnswering(t *testing.T) {
	api := &fakeAPI{docs: map[string]string{"apis/example.com/v1": widgetDoc}}
	l := schemacheck.NewLoader(api, time.Nanosecond)
	_, err := l.Schema(context.Background(), widget)
	require.NoError(t, err)

	api.err = errors.New("connection refused")
	s, err := l.Schema(context.Background(), widget)

	require.NoError(t, err)
	assert.NotNil(t, s)
}
