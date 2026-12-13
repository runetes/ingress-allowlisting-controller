package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDocsShowTheParitySamples verifies docs/allowlist-patch.md shows every sample of
// config/samples/parity exactly as the tests run it, so a user copies what is tested and an edit of
// a sample cannot leave the page behind.
func TestDocsShowTheParitySamples(t *testing.T) {
	doc, err := os.ReadFile("../../docs/allowlist-patch.md")
	require.NoError(t, err)
	samples, err := filepath.Glob("../../config/samples/parity/*.yaml")
	require.NoError(t, err)
	require.Len(t, samples, 8, "one sample per legacy writer, two for Istio L7, two for Traefik")

	for _, path := range samples {
		sample, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Contains(t, string(doc), "```yaml\n"+strings.TrimSpace(string(sample))+"\n```", filepath.Base(path))
	}
}

// TestDocsHaveOneSectionPerLegacyWriter verifies the migration section names each legacy flag with
// its deprecation, and the writers whose behaviour the patch kinds cannot yet reproduce.
func TestDocsHaveOneSectionPerLegacyWriter(t *testing.T) {
	doc, err := os.ReadFile("../../docs/allowlist-patch.md")
	require.NoError(t, err)
	for _, heading := range []string{
		"### Ingress (`--ingress-support-enabled`)",
		"### Service (`--service-support-enabled`)",
		"### NetworkPolicy (`--networkpolicy-support-enabled`)",
		"### Istio L4 (`--gateway-support-enabled`)",
		"### Istio L7 (`--httproute-support-enabled`)",
		"### Traefik (`--httproute-support-enabled`)",
	} {
		assert.Contains(t, string(doc), "\n"+heading+"\n")
	}
	for _, flagName := range legacyWriterFlags {
		assert.Contains(t, string(doc), "`--"+flagName+"`", "the page names the flag")
	}
}
