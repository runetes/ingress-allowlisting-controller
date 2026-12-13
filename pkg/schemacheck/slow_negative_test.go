package schemacheck_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runetes/ingress-allowlisting-controller/pkg/schemacheck"
)

// TestLoaderIsNotPoisonedByACallerThatGaveUp verifies a caller whose deadline ends before the server
// answers says nothing of the server: the request goes on, and the next caller is served by it.
func TestLoaderIsNotPoisonedByACallerThatGaveUp(t *testing.T) {
	api := &fakeAPI{docs: map[string]string{"apis/example.com/v1": widgetDoc}, gate: make(chan struct{})}
	l := schemacheck.NewLoader(api, time.Minute)

	short, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_, err := l.Schema(short, widget)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	go func() { time.Sleep(150 * time.Millisecond); close(api.gate) }() // the fetch completes
	long, cancelLong := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelLong()
	s, err := l.Schema(long, widget)

	require.NoError(t, err, "the next caller is not refused because the first one stopped waiting")
	assert.NotNil(t, s)
	assert.EqualValues(t, 1, api.pathsCalls.Load(), "it was served by the request already running")
}
