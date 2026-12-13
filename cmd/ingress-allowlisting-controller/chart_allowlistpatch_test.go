package main

import (
	"bytes"
	"errors"
	"io"
	"os/exec"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

// renderChart renders the chart with the given arguments (--set, --include-crds, ...).
func renderChart(t *testing.T, args ...string) []byte {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	// Stdout only: helm warns on stderr about the symlinked CRDs.
	out, err := exec.Command("helm", append([]string{"template", "test", "../../helm-chart/ingress-allowlisting-controller", "--namespace", "iac-test"}, args...)...).Output()
	require.NoError(t, err)
	return out
}

// renderedDocuments decodes every object of a YAML stream into T (the ones of another kind decode
// into zero fields, so the caller filters on Kind).
func renderedDocuments[T any](t *testing.T, stream []byte) []T {
	t.Helper()
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(stream), 4096)
	var all []T
	for {
		var doc T
		err := decoder.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return all
		}
		require.NoError(t, err)
		all = append(all, doc)
	}
}

func controllerArgs(t *testing.T, stream []byte) []string {
	t.Helper()
	for _, d := range renderedDocuments[appsv1.Deployment](t, stream) {
		if d.Kind == "Deployment" {
			return d.Spec.Template.Spec.Containers[0].Args
		}
	}
	require.Fail(t, "no Deployment rendered")
	return nil
}

// controllerRules are the rules of the controller's own ClusterRole, named after the release.
func controllerRules(t *testing.T, stream []byte) []rbacv1.PolicyRule {
	t.Helper()
	for _, r := range renderedDocuments[rbacv1.ClusterRole](t, stream) {
		if r.Kind == "ClusterRole" && r.Name == "test" {
			return r.Rules
		}
	}
	require.Fail(t, "no controller ClusterRole rendered")
	return nil
}

func rulesFor(rules []rbacv1.PolicyRule, group, resource string) []rbacv1.PolicyRule {
	var found []rbacv1.PolicyRule
	for _, r := range rules {
		if slices.Contains(r.APIGroups, group) && slices.Contains(r.Resources, resource) {
			found = append(found, r)
		}
	}
	return found
}

// TestChartInstallsTheSixCRDs verifies the chart ships the CIDRs and ClusterCIDRs CRDs and the four
// of the patch and generate kinds, so a release needs no separate kubectl apply.
func TestChartInstallsTheSixCRDs(t *testing.T) {
	var names []string
	for _, crd := range renderedDocuments[apiextensionsv1.CustomResourceDefinition](t, renderChart(t, "--include-crds")) {
		if crd.Kind == "CustomResourceDefinition" {
			names = append(names, crd.Name)
		}
	}
	assert.ElementsMatch(t, []string{
		"cidrs.ipam.runetes.dev",
		"clustercidrs.ipam.runetes.dev",
		"allowlistpatches.ipam.runetes.dev",
		"clusterallowlistpatches.ipam.runetes.dev",
		"allowlistgenerates.ipam.runetes.dev",
		"clusterallowlistgenerates.ipam.runetes.dev",
	}, names)
}

// TestChartAllowListPatchIsOffByDefault verifies the default install runs none of the patch and
// generate controllers and grants nothing on their kinds.
func TestChartAllowListPatchIsOffByDefault(t *testing.T) {
	out := renderChart(t)
	assert.NotContains(t, controllerArgs(t, out), "--allowlist-patch-enabled")
	for _, resource := range []string{"allowlistpatches", "clusterallowlistpatches", "allowlistgenerates", "clusterallowlistgenerates"} {
		assert.Empty(t, rulesFor(controllerRules(t, out), "ipam.runetes.dev", resource), resource)
	}
}

// TestChartAllowListPatchGrantsWhatThePreflightChecks verifies allowlistPatch.enabled passes the
// flag and grants, and only grants, what the startup check of the flag asks for: the four kinds
// and the patch of their status. The targets of the objects are the user's to grant (rbac.extraRules).
func TestChartAllowListPatchGrantsWhatThePreflightChecks(t *testing.T) {
	out := renderChart(t, "--set", "allowlistPatch.enabled=true")
	assert.Contains(t, controllerArgs(t, out), "--allowlist-patch-enabled")
	for _, arg := range controllerArgs(t, out) {
		assert.NotContains(t, arg, "--allowlist-patch-cel-cost-limit", "no limit set, the controller's default applies")
	}

	rules := parseRoles(t, out)
	l4, l7 := allWriters()
	required := requiredPermissions(rbacFeatures{allowListPatch: true, webhook: true}, l4, l7) // the webhook is on with it
	for _, p := range required {
		assert.True(t, granted(rules, p), "not granted by the chart: %+v", p)
	}
	assert.Empty(t, grantedBeyond(rules.cluster, required), "granted and never checked")
}

func TestChartAllowListPatchCELCostLimit(t *testing.T) {
	out := renderChart(t, "--set", "allowlistPatch.enabled=true,allowlistPatch.celCostLimit=500000")
	assert.Contains(t, controllerArgs(t, out), "--allowlist-patch-cel-cost-limit=500000")

	out = renderChart(t, "--set", "allowlistPatch.celCostLimit=500000")
	assert.NotContains(t, controllerArgs(t, out), "--allowlist-patch-cel-cost-limit=500000", "only with the controllers on")
}

// TestChartExtraRules verifies rbac.extraRules reach the controller's own ClusterRole, verbatim:
// the access to the kinds the patch and generate objects target and generate is the user's.
func TestChartExtraRules(t *testing.T) {
	extra := `rbac.extraRules=[{"apiGroups":["networking.k8s.io"],"resources":["ingresses"],"verbs":["get","list","watch","patch"]},{"apiGroups":["security.istio.io"],"resources":["authorizationpolicies"],"verbs":["get","list","watch","create","patch","delete"]}]`
	rules := controllerRules(t, renderChart(t, "--set-json", extra))
	assert.Contains(t, rules, rbacv1.PolicyRule{
		APIGroups: []string{"networking.k8s.io"}, Resources: []string{"ingresses"}, Verbs: []string{"get", "list", "watch", "patch"},
	})
	assert.Contains(t, rules, rbacv1.PolicyRule{
		APIGroups: []string{"security.istio.io"}, Resources: []string{"authorizationpolicies"}, Verbs: []string{"get", "list", "watch", "create", "patch", "delete"},
	})

	assert.Empty(t, rulesFor(controllerRules(t, renderChart(t)), "security.istio.io", "authorizationpolicies"), "none by default")
}
