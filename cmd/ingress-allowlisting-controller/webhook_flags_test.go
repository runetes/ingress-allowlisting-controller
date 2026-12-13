package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestValidateWebhook verifies the webhook is refused without the controllers it validates for, and
// with a port that cannot be listened on; it is off, and checks nothing, by default.
func TestValidateWebhook(t *testing.T) {
	assert.NoError(t, validateWebhook(false, false, 0), "off by default")
	assert.NoError(t, validateWebhook(true, true, 9443))

	err := validateWebhook(false, true, 9443)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--allowlist-patch-enabled")

	assert.Error(t, validateWebhook(true, true, 0))
	assert.Error(t, validateWebhook(true, true, 70000))
}
