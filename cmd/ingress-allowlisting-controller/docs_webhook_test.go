package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDocsDescribeTheWebhook verifies the page says what the webhook refuses and warns of, names
// its flags and its chart values, and that the README points to it.
func TestDocsDescribeTheWebhook(t *testing.T) {
	doc, err := os.ReadFile("../../docs/allowlist-patch.md")
	require.NoError(t, err)
	readme, err := os.ReadFile("../../README.md")
	require.NoError(t, err)

	assert.Contains(t, string(doc), "\n## Validation by the admission webhook\n")
	for _, name := range []string{"--allowlist-patch-webhook-enabled", "--webhook-port", "--webhook-cert-dir"} {
		assert.Contains(t, string(doc), "`"+name, name)
	}
	for _, value := range []string{"allowlistPatch.webhook.enabled", "allowlistPatch.webhook.failurePolicy", "allowlistPatch.webhook.certificate.source", "certificate.issuerRef"} {
		assert.Contains(t, string(doc), value, value)
	}
	assert.Contains(t, string(readme), "docs/allowlist-patch.md#validation-by-the-admission-webhook")
}
