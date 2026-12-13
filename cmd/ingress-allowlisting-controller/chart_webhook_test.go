package main

import (
	"crypto/x509"
	"encoding/pem"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"

	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

const (
	webhookOn      = "allowlistPatch.enabled=true"
	webhookService = "test-webhook"
	webhookHost    = "test-webhook.iac-test.svc"
)

// unstructuredDoc is a rendered object of a kind the test has no type for (cert-manager's).
type unstructuredDoc map[string]any

func (d unstructuredDoc) name(t *testing.T) string {
	t.Helper()
	meta, _ := d["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	require.NotEmpty(t, name)
	return name
}

func (d unstructuredDoc) spec(t *testing.T) map[string]any {
	t.Helper()
	spec, ok := d["spec"].(map[string]any)
	require.True(t, ok, "no spec in %v", d)
	return spec
}

// ofKind returns the rendered objects of a kind, decoded into T.
func ofKind[T any](t *testing.T, stream []byte, kind string) []T {
	t.Helper()
	var out []T
	for _, d := range renderedDocuments[map[string]any](t, stream) {
		if d["kind"] != kind {
			continue
		}
		raw, err := yaml.Marshal(d)
		require.NoError(t, err)
		var typed T
		require.NoError(t, yaml.Unmarshal(raw, &typed))
		out = append(out, typed)
	}
	return out
}

// helmFailure renders the chart with args, expects helm to refuse, and returns what it said.
func helmFailure(t *testing.T, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	out, err := exec.Command("helm", append([]string{"template", "test", "../../helm-chart/ingress-allowlisting-controller", "--namespace", "iac-test"}, args...)...).CombinedOutput()
	require.Error(t, err, string(out))
	return string(out)
}

func webhookConfigurations(t *testing.T, out []byte) []admissionregistrationv1.ValidatingWebhookConfiguration {
	t.Helper()
	var found []admissionregistrationv1.ValidatingWebhookConfiguration
	for _, c := range renderedDocuments[admissionregistrationv1.ValidatingWebhookConfiguration](t, out) {
		if c.Kind == "ValidatingWebhookConfiguration" {
			found = append(found, c)
		}
	}
	return found
}

func deployment(t *testing.T, out []byte) appsv1.Deployment {
	t.Helper()
	for _, d := range renderedDocuments[appsv1.Deployment](t, out) {
		if d.Kind == "Deployment" {
			return d
		}
	}
	require.Fail(t, "no Deployment rendered")
	return appsv1.Deployment{}
}

// TestChartWebhookIsOnlyRenderedWithTheControllers verifies the webhook belongs to the patch and
// generate controllers: nothing of it is rendered by default, nor when only the webhook is asked for,
// and it can be switched off.
func TestChartWebhookIsOnlyRenderedWithTheControllers(t *testing.T) {
	for name, args := range map[string][]string{
		"default":                  nil,
		"the webhook alone":        {"--set", "allowlistPatch.webhook.enabled=true"},
		"the controllers, no hook": {"--set", webhookOn + ",allowlistPatch.webhook.enabled=false"},
	} {
		t.Run(name, func(t *testing.T) {
			out := renderChart(t, args...)
			assert.Empty(t, webhookConfigurations(t, out))
			assert.Empty(t, ofKind[corev1.Service](t, out, "Service"))
			assert.Empty(t, ofKind[corev1.Secret](t, out, "Secret"))
			for _, arg := range controllerArgs(t, out) {
				assert.NotContains(t, arg, "webhook")
			}
			for _, c := range deployment(t, out).Spec.Template.Spec.Containers {
				assert.Empty(t, c.VolumeMounts)
			}
		})
	}
}

// TestChartWebhookConfiguration verifies what the API server calls and when: the four kinds only,
// on create and update of the objects (not their status), failing closed, over the chart's Service.
func TestChartWebhookConfiguration(t *testing.T) {
	out := renderChart(t, "--set", webhookOn)

	configs := webhookConfigurations(t, out)
	require.Len(t, configs, 1)
	require.Len(t, configs[0].Webhooks, 1)
	hook := configs[0].Webhooks[0]

	require.NotNil(t, hook.FailurePolicy)
	assert.Equal(t, admissionregistrationv1.Fail, *hook.FailurePolicy, "fails closed, for these kinds only")
	require.Len(t, hook.Rules, 1, "no other kind is sent to the webhook, so a webhook that is down blocks nothing else")
	rule := hook.Rules[0]
	assert.Equal(t, []string{"ipam.runetes.dev"}, rule.APIGroups)
	assert.Equal(t, []string{"v1alpha1"}, rule.APIVersions)
	assert.Equal(t, generic.Resources, rule.Resources, "the four kinds, not their status subresource")
	assert.Equal(t, []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update}, rule.Operations)
	assert.Nil(t, hook.NamespaceSelector)
	assert.Nil(t, hook.ObjectSelector)

	assert.Equal(t, []string{"v1"}, hook.AdmissionReviewVersions)
	require.NotNil(t, hook.SideEffects)
	assert.Equal(t, admissionregistrationv1.SideEffectClassNone, *hook.SideEffects, "the dry-runs it makes change nothing")
	require.NotNil(t, hook.TimeoutSeconds)
	assert.LessOrEqual(t, *hook.TimeoutSeconds, int32(10))

	svc := hook.ClientConfig.Service
	require.NotNil(t, svc)
	assert.Equal(t, webhookService, svc.Name)
	assert.Equal(t, "iac-test", svc.Namespace)
	require.NotNil(t, svc.Path)
	assert.Equal(t, generic.ValidatePath, *svc.Path)
	assert.Nil(t, hook.ClientConfig.URL)
}

func TestChartWebhookFailurePolicy(t *testing.T) {
	out := renderChart(t, "--set", webhookOn+",allowlistPatch.webhook.failurePolicy=Ignore")
	require.NotNil(t, webhookConfigurations(t, out)[0].Webhooks[0].FailurePolicy)
	assert.Equal(t, admissionregistrationv1.Ignore, *webhookConfigurations(t, out)[0].Webhooks[0].FailurePolicy)

	assert.Contains(t, helmFailure(t, "--set", webhookOn+",allowlistPatch.webhook.failurePolicy=Maybe"), "failurePolicy")
}

// TestChartWebhookIsServedByEveryReplica verifies the Service reaches every pod of the release, the
// controller serves the webhook on the port it names, and the certificate is read from the Secret.
func TestChartWebhookIsServedByEveryReplica(t *testing.T) {
	out := renderChart(t, "--set", webhookOn+",leaderElection.enabled=true,replicaCount=2")
	d := deployment(t, out)
	container := d.Spec.Template.Spec.Containers[0]

	assert.Contains(t, container.Args, "--allowlist-patch-webhook-enabled")
	assert.Contains(t, container.Args, "--webhook-port=9443")
	assert.Contains(t, container.Args, "--webhook-cert-dir=/etc/webhook/certs")
	var port *corev1.ContainerPort
	for i := range container.Ports {
		if container.Ports[i].Name == "webhook" {
			port = &container.Ports[i]
		}
	}
	require.NotNil(t, port, "the port is named, the Service targets the name")
	assert.EqualValues(t, 9443, port.ContainerPort)

	require.Len(t, container.VolumeMounts, 1)
	assert.Equal(t, "/etc/webhook/certs", container.VolumeMounts[0].MountPath)
	assert.True(t, container.VolumeMounts[0].ReadOnly)
	require.Len(t, d.Spec.Template.Spec.Volumes, 1)
	require.NotNil(t, d.Spec.Template.Spec.Volumes[0].Secret)
	assert.Equal(t, "test-webhook-tls", d.Spec.Template.Spec.Volumes[0].Secret.SecretName)

	services := ofKind[corev1.Service](t, out, "Service")
	require.Len(t, services, 1)
	assert.Equal(t, webhookService, services[0].Name)
	assert.Equal(t, d.Spec.Selector.MatchLabels, services[0].Spec.Selector, "every pod of the Deployment, the leader or not")
	require.Len(t, services[0].Spec.Ports, 1)
	assert.EqualValues(t, 443, services[0].Spec.Ports[0].Port)
	assert.Equal(t, "webhook", services[0].Spec.Ports[0].TargetPort.StrVal)

	assert.Contains(t, controllerArgs(t, renderChart(t, "--set", webhookOn+",allowlistPatch.webhook.port=9555")), "--webhook-port=9555")
}

// TestChartWebhookCertificateIsGeneratedWithoutCertManager verifies the fallback: without cert-manager
// the chart makes a CA and a certificate for the Service, and injects the CA as the caBundle.
func TestChartWebhookCertificateIsGeneratedWithoutCertManager(t *testing.T) {
	out := renderChart(t, "--set", webhookOn)

	assert.Empty(t, ofKind[unstructuredDoc](t, out, "Certificate"), "cert-manager is not installed")
	secrets := ofKind[corev1.Secret](t, out, "Secret")
	require.Len(t, secrets, 1)
	assert.Equal(t, "test-webhook-tls", secrets[0].Name)
	assert.Equal(t, corev1.SecretTypeTLS, secrets[0].Type)
	for _, key := range []string{"tls.crt", "tls.key", "ca.crt"} {
		assert.NotEmpty(t, secrets[0].Data[key], key)
	}

	hook := webhookConfigurations(t, out)[0].Webhooks[0]
	assert.Equal(t, secrets[0].Data["ca.crt"], hook.ClientConfig.CABundle, "the API server trusts the CA that signed the certificate")

	block, _ := pem.Decode(secrets[0].Data["tls.crt"])
	require.NotNil(t, block)
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(hook.ClientConfig.CABundle))
	for _, host := range []string{webhookHost, webhookHost + ".cluster.local"} {
		_, err = cert.Verify(x509.VerifyOptions{DNSName: host, Roots: roots})
		assert.NoError(t, err, host)
	}
}

// TestChartWebhookCertificateFromCertManager verifies cert-manager is used when it is installed: a
// Certificate for the Service, a self-signed Issuer unless one is named, and the CA injected into the
// webhook configuration by cert-manager, so no caBundle is written.
func TestChartWebhookCertificateFromCertManager(t *testing.T) {
	for name, args := range map[string][]string{
		"detected":  {"--api-versions", "cert-manager.io/v1", "--set", webhookOn},
		"requested": {"--set", webhookOn + ",allowlistPatch.webhook.certificate.source=cert-manager"},
	} {
		t.Run(name, func(t *testing.T) {
			out := renderChart(t, args...)

			assert.Empty(t, ofKind[corev1.Secret](t, out, "Secret"), "cert-manager makes the Secret")
			certs := ofKind[unstructuredDoc](t, out, "Certificate")
			require.Len(t, certs, 1)
			spec := certs[0].spec(t)
			assert.Equal(t, "test-webhook-tls", spec["secretName"])
			assert.ElementsMatch(t, []any{webhookHost, webhookHost + ".cluster.local"}, spec["dnsNames"])
			assert.Equal(t, map[string]any{"name": "test-webhook-selfsigned", "kind": "Issuer", "group": "cert-manager.io"}, spec["issuerRef"])
			issuers := ofKind[unstructuredDoc](t, out, "Issuer")
			require.Len(t, issuers, 1)
			assert.Equal(t, "test-webhook-selfsigned", issuers[0].name(t))
			assert.Contains(t, issuers[0].spec(t), "selfSigned")

			config := webhookConfigurations(t, out)[0]
			assert.Equal(t, "iac-test/test-webhook", config.Annotations["cert-manager.io/inject-ca-from"])
			assert.Empty(t, config.Webhooks[0].ClientConfig.CABundle)
		})
	}
}

func TestChartWebhookCertificateIssuerRef(t *testing.T) {
	out := renderChart(t, "--set", webhookOn+",allowlistPatch.webhook.certificate.source=cert-manager,allowlistPatch.webhook.certificate.issuerRef.name=corp-ca,allowlistPatch.webhook.certificate.issuerRef.kind=ClusterIssuer")

	assert.Empty(t, ofKind[unstructuredDoc](t, out, "Issuer"), "the issuer is the user's")
	certs := ofKind[unstructuredDoc](t, out, "Certificate")
	require.Len(t, certs, 1)
	assert.Equal(t, map[string]any{"name": "corp-ca", "kind": "ClusterIssuer", "group": "cert-manager.io"}, certs[0].spec(t)["issuerRef"])
}

func TestChartWebhookCertificateSourceIsChecked(t *testing.T) {
	assert.Contains(t, helmFailure(t, "--set", webhookOn+",allowlistPatch.webhook.certificate.source=magic"), "certificate.source")
}

// TestChartWebhookNeedsOnlyReadsOfDiscoveryAndOpenAPI verifies the webhook adds no access to
// resources: it reads the discovery and OpenAPI documents of the API server, and its dry-runs use
// the patch and create the objects already need (rbac.extraRules).
func TestChartWebhookNeedsOnlyReadsOfDiscoveryAndOpenAPI(t *testing.T) {
	with := controllerRules(t, renderChart(t, "--set", webhookOn))
	without := controllerRules(t, renderChart(t, "--set", webhookOn+",allowlistPatch.webhook.enabled=false"))

	var added []rbacv1.PolicyRule
	for _, r := range with {
		if !containsRule(without, r) {
			added = append(added, r)
		}
	}
	require.Len(t, added, 2)
	assert.Empty(t, added[0].Resources, "no resource")
	assert.Equal(t, []string{"get"}, added[0].Verbs)
	assert.Subset(t, added[0].NonResourceURLs, []string{"/openapi/v3", "/openapi/v3/*", "/api", "/apis"})
	assert.Len(t, without, len(with)-2)
	// Before each read and write of the dry-run, which the controller makes with its own
	// credentials, it asks whether the requester may make it: creating a review is all it needs.
	assert.Equal(t, rbacv1.PolicyRule{APIGroups: []string{"authorization.k8s.io"}, Resources: []string{"subjectaccessreviews"}, Verbs: []string{"create"}}, added[1])
}

// TestChartWebhookTimeout verifies the dry-runs stop before the API server stops waiting, and that a
// timeout the API server would not honour is refused.
func TestChartWebhookTimeout(t *testing.T) {
	assert.Contains(t, controllerArgs(t, renderChart(t, "--set", webhookOn)), "--webhook-dry-run-timeout=7s")

	out := renderChart(t, "--set", webhookOn+",allowlistPatch.webhook.timeoutSeconds=30")
	assert.Contains(t, controllerArgs(t, out), "--webhook-dry-run-timeout=27s")
	require.NotNil(t, webhookConfigurations(t, out)[0].Webhooks[0].TimeoutSeconds)
	assert.EqualValues(t, 30, *webhookConfigurations(t, out)[0].Webhooks[0].TimeoutSeconds)

	for _, bad := range []string{"4", "31"} {
		assert.Contains(t, helmFailure(t, "--set", webhookOn+",allowlistPatch.webhook.timeoutSeconds="+bad), "timeoutSeconds")
	}
}

func containsRule(rules []rbacv1.PolicyRule, want rbacv1.PolicyRule) bool {
	for _, r := range rules {
		if equalRules(r, want) {
			return true
		}
	}
	return false
}

func equalRules(a, b rbacv1.PolicyRule) bool {
	return assert.ObjectsAreEqual(a, b)
}

// TestChartWebhookPortIsOpenInThePodNetworkPolicy verifies the API server can reach the webhook
// when the pod's NetworkPolicy is on: its address is not a pod or a namespace, so the port is open
// to all, as the probe port is, and it is closed when the webhook is off.
func TestChartWebhookPortIsOpenInThePodNetworkPolicy(t *testing.T) {
	policy := func(args ...string) networkingv1.NetworkPolicy {
		t.Helper()
		for _, p := range renderedDocuments[networkingv1.NetworkPolicy](t, renderChart(t, args...)) {
			if p.Kind == "NetworkPolicy" {
				return p
			}
		}
		require.Fail(t, "no NetworkPolicy rendered")
		return networkingv1.NetworkPolicy{}
	}
	openPorts := func(p networkingv1.NetworkPolicy) (ports []int32) {
		for _, rule := range p.Spec.Ingress {
			if len(rule.From) == 0 {
				for _, port := range rule.Ports {
					ports = append(ports, port.Port.IntVal)
				}
			}
		}
		return ports
	}

	assert.Equal(t, []int32{8081, 9443}, openPorts(policy("--set", webhookOn+",podNetworkPolicy.enabled=true")))
	assert.Equal(t, []int32{8081, 9555}, openPorts(policy("--set", webhookOn+",podNetworkPolicy.enabled=true,allowlistPatch.webhook.port=9555")))
	assert.Equal(t, []int32{8081}, openPorts(policy("--set", webhookOn+",podNetworkPolicy.enabled=true,allowlistPatch.webhook.enabled=false")))
	assert.Equal(t, []int32{8081}, openPorts(policy("--set", "podNetworkPolicy.enabled=true")))
}
