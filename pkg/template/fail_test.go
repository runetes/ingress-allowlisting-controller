package template_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

func TestFailIsATypedErrorWithReasonAndMessage(t *testing.T) {
	e, _ := newEngine(t, nil)

	_, err := e.Eval(context.Background(), `fail("MultipleRulesNotSupported", "split it")`, template.Vars{"self": fakeIngress()})

	var failed *template.FailError
	require.True(t, errors.As(err, &failed), "got %v", err)
	assert.Equal(t, "MultipleRulesNotSupported", failed.Reason)
	assert.Equal(t, "split it", failed.Message)
}

func TestFailWithoutReasonUsesTemplateFailed(t *testing.T) {
	e, _ := newEngine(t, nil)

	_, err := e.Eval(context.Background(), `fail("nope")`, nil)

	var failed *template.FailError
	require.True(t, errors.As(err, &failed), "got %v", err)
	assert.Equal(t, template.DefaultFailReason, failed.Reason)
	assert.Equal(t, "nope", failed.Message)
}

func TestFailOnlyFiresWhereTheBranchIsTaken(t *testing.T) {
	e, _ := newEngine(t, nil)
	expr := `size(.self.metadata.name) > 3 ? fail("TooLong", "name") : {"ok": true}`

	got, err := e.Eval(context.Background(), expr, template.Vars{"self": map[string]any{"metadata": map[string]any{"name": "ab"}}})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"ok": true}, got)

	_, err = e.Eval(context.Background(), expr, template.Vars{"self": map[string]any{"metadata": map[string]any{"name": "abcd"}}})
	var failed *template.FailError
	assert.True(t, errors.As(err, &failed))
}

func TestBindNamesAnIntermediateValue(t *testing.T) {
	e, _ := newEngine(t, nil)

	got, err := e.Eval(context.Background(), `cel.bind(n, .self.metadata.name, n + "-" + n)`, template.Vars{"self": fakeIngress()})

	require.NoError(t, err)
	assert.Equal(t, "web-web", got)
}
