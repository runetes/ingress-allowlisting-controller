package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"
)

const packageScript = "hack/package-chart.sh"

// TestChartPackage verifies what the CI publishes: the versions and image it is asked for, the CRDs
// (symlinks in git) and the source repository, without touching the tracked chart.
func TestChartPackage(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	chart := "../../helm-chart/ingress-allowlisting-controller"
	tracked := func() (files []string) {
		for _, name := range []string{"Chart.yaml", "values.yaml"} {
			content, err := os.ReadFile(filepath.Join(chart, name))
			require.NoError(t, err)
			files = append(files, string(content))
		}
		return files
	}
	before := tracked()

	dir := t.TempDir()
	image := "ghcr.io/runetes/ingress-allowlisting-controller:1.2.3"
	out, err := exec.Command("../../"+packageScript, "1.2.3", "1.2.3", image, dir).CombinedOutput()
	require.NoError(t, err, string(out))
	assert.Equal(t, before, tracked())
	pkg := filepath.Join(dir, "ingress-allowlisting-controller-1.2.3.tgz")

	var metadata struct {
		Version    string   `json:"version"`
		AppVersion string   `json:"appVersion"`
		Sources    []string `json:"sources"`
	}
	require.NoError(t, yaml.Unmarshal(helmOutput(t, "show", "chart", pkg), &metadata))
	assert.Equal(t, "1.2.3", metadata.Version)
	assert.Equal(t, "1.2.3", metadata.AppVersion)
	assert.Equal(t, []string{"https://github.com/runetes/ingress-allowlisting-controller"}, metadata.Sources)

	var deployment appsv1.Deployment
	require.NoError(t, yaml.Unmarshal(helmOutput(t, "template", "test", pkg, "--show-only", "templates/deployment.yaml"), &deployment))
	assert.Equal(t, image, deployment.Spec.Template.Spec.Containers[0].Image)

	crds := string(helmOutput(t, "show", "crds", pkg))
	assert.Contains(t, crds, "name: cidrs.ipam.runetes.dev")
	assert.Contains(t, crds, "name: clustercidrs.ipam.runetes.dev")
	for _, name := range []string{"allowlistpatches", "clusterallowlistpatches", "allowlistgenerates", "clusterallowlistgenerates"} {
		assert.Contains(t, crds, "name: "+name+".ipam.runetes.dev", "the published chart installs the four kinds")
	}
}

// TestChartPackageFailsWithoutImageValue: a chart whose default image can't be set must not be
// published with another commit's image.
func TestChartPackageFailsWithoutImageValue(t *testing.T) {
	root := t.TempDir()
	script, err := os.ReadFile("../../" + packageScript)
	require.NoError(t, err)
	chart := filepath.Join(root, "helm-chart", "ingress-allowlisting-controller")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "hack"), 0o750))
	require.NoError(t, os.MkdirAll(chart, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, packageScript), script, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(chart, "values.yaml"), []byte("image:\n  repository: renamed\n"), 0o600))

	out, err := exec.Command(filepath.Join(root, packageScript), "1.2.3", "1.2.3", "example.com/image:1.2.3", t.TempDir()).CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "image.fullyQualifiedURL")
}

func helmOutput(t *testing.T, args ...string) []byte {
	t.Helper()
	out, err := exec.Command("helm", args...).Output()
	require.NoError(t, err)
	return out
}
