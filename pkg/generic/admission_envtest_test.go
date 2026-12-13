package generic_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/yaml"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

// The admission tests run the validating webhook of the four kinds, as the controller serves it, on
// an API server of their own: the webhook would refuse the objects the other tests create on purpose
// to see them reported Invalid.

// admissionCostLimit is small enough for a test to exceed it with a short expression, large enough
// for the parity samples.
const admissionCostLimit = 300

var (
	admissionOnce   sync.Once
	admissionEnv    *envtest.Environment
	admissionCfg    *rest.Config
	admissionErr    error
	admissionCancel context.CancelFunc
)

// stopAdmission is called by TestMain.
func stopAdmission() {
	if admissionCancel != nil {
		admissionCancel()
	}
	if admissionEnv != nil {
		_ = admissionEnv.Stop()
	}
}

// webhookConfiguration is what the chart installs: failurePolicy Fail, for the four kinds only.
func webhookConfiguration() *admissionregistrationv1.ValidatingWebhookConfiguration {
	fail, none, equivalent := admissionregistrationv1.Fail, admissionregistrationv1.SideEffectClassNone, admissionregistrationv1.Equivalent
	path := generic.ValidatePath
	return &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "allowlist-patch"},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{{
			Name:                    "allowlist.ipam.runetes.dev",
			AdmissionReviewVersions: []string{"v1"},
			SideEffects:             &none,
			FailurePolicy:           &fail,
			MatchPolicy:             &equivalent,
			ClientConfig: admissionregistrationv1.WebhookClientConfig{
				Service: &admissionregistrationv1.ServiceReference{Name: "webhook", Namespace: "default", Path: &path},
			},
			Rules: []admissionregistrationv1.RuleWithOperations{{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
				Rule: admissionregistrationv1.Rule{
					APIGroups: []string{"ipam.runetes.dev"}, APIVersions: []string{"v1alpha1"},
					Resources: generic.Resources,
				},
			}},
		}},
	}
}

// admissionAPI starts the API server with the webhook installed and the controller's manager
// serving it, once.
func admissionAPI(t *testing.T) *rest.Config {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		if os.Getenv("RUN_INTEGRATION_TESTS") == "true" {
			t.Fatal("KUBEBUILDER_ASSETS is not set: install the envtest binaries (make envtest)")
		}
		t.Skip("KUBEBUILDER_ASSETS is not set: run `make envtest` and export it to run the envtest tests")
	}
	admissionOnce.Do(func() {
		ctrl.SetLogger(logr.Discard())
		admissionEnv = &envtest.Environment{
			CRDDirectoryPaths:     []string{"../../config/crd/bases"},
			ErrorIfCRDPathMissing: true,
			WebhookInstallOptions: envtest.WebhookInstallOptions{ValidatingWebhooks: []*admissionregistrationv1.ValidatingWebhookConfiguration{webhookConfiguration()}},
		}
		if admissionCfg, admissionErr = admissionEnv.Start(); admissionErr != nil {
			return
		}
		wh := admissionEnv.WebhookInstallOptions
		mgr, err := ctrl.NewManager(admissionCfg, ctrl.Options{
			Scheme:        testSchemeFor(),
			Metrics:       metricsserver.Options{BindAddress: "0"},
			WebhookServer: webhook.NewServer(webhook.Options{Host: wh.LocalServingHost, Port: wh.LocalServingPort, CertDir: wh.LocalServingCertDir}),
		})
		if err != nil {
			admissionErr = err
			return
		}
		if admissionErr = generic.SetupWebhook(mgr, generic.Options{CELCostLimit: admissionCostLimit, SchemaTTL: time.Minute}); admissionErr != nil {
			return
		}
		var ctx context.Context
		ctx, admissionCancel = context.WithCancel(context.Background())
		go func() { _ = mgr.Start(ctx) }()
		admissionErr = wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 30*time.Second, true, func(context.Context) (bool, error) {
			return mgr.GetWebhookServer().StartedChecker()(nil) == nil, nil
		})
	})
	require.NoError(t, admissionErr)
	return admissionCfg
}

// warnings records the Warning headers of the responses of a client.
type warnings struct {
	mu   sync.Mutex
	seen []string
}

func (w *warnings) HandleWarningHeaderWithContext(_ context.Context, _ int, _ string, text string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.seen = append(w.seen, text)
}

func (w *warnings) take() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.seen
	w.seen = nil
	return out
}

// admissionClient is a client of the API server with the webhook, and the warnings it receives.
func admissionClient(t *testing.T) (client.Client, *warnings) {
	t.Helper()
	cfg := rest.CopyConfig(admissionAPI(t))
	w := &warnings{}
	cfg.WarningHandlerWithContext = w
	c, err := client.New(cfg, client.Options{Scheme: testScheme(t)})
	require.NoError(t, err)
	return c, w
}

// decodeObject reads a YAML document into the typed object of its kind.
func decodeObject(t *testing.T, src string) client.Object {
	t.Helper()
	var meta metav1.TypeMeta
	require.NoError(t, yaml.Unmarshal([]byte(src), &meta))
	obj, err := testScheme(t).New(schema.FromAPIVersionAndKind(meta.APIVersion, meta.Kind))
	require.NoError(t, err)
	require.NoError(t, yaml.UnmarshalStrict([]byte(src), obj), src)
	return obj.(client.Object)
}

func anyWarning(all []string, part string) bool {
	for _, w := range all {
		if strings.Contains(w, part) {
			return true
		}
	}
	return false
}

// admissionCases are objects the webhook admits and refuses, one per kind of mistake. NS is the
// namespace of the test. A refusal names the field and says what is wrong; the targets are the
// built-in kinds the API server serves the schema of.
var admissionCases = []struct {
	name   string
	object string
	// refused lists what the refusal says; empty when the object is admitted.
	refused []string
	// warned lists what the warnings say.
	warned []string
}{
	{
		name: "a patch that fits its kind is admitted, and says no target matches yet",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListPatch
metadata: {name: ok, namespace: NS}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  match: size(findAllCIDRS(.self)) > 0
  patch:
    metadata:
      annotations:
        nginx.ingress.kubernetes.io/whitelist-source-range: join(.cidrs, ",")
    spec:
      ingressClassName: '"nginx"'`,
		warned: []string{"no Ingress matches yet"},
	},
	{
		name: "an unknown field of the patched kind is refused with its path",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListPatch
metadata: {name: unknown-field, namespace: NS}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  patch:
    spec:
      rulez: []`,
		refused: []string{"spec.patch.spec.rulez", "unknown field", "rules"},
	},
	{
		name: "an expression of the wrong type for its field is refused",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListPatch
metadata: {name: wrong-type, namespace: NS}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  patch:
    spec:
      ingressClassName: 1 + 2`,
		refused: []string{"spec.patch.spec.ingressClassName", "evaluates to a int", "wants string"},
	},
	{
		name: "a literal of the wrong type is refused",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: ClusterAllowListPatch
metadata: {name: wrong-literal}
spec:
  targetRef: {apiVersion: v1, kind: Service}
  patch:
    spec:
      externalTrafficPolicy: 5
      sessionAffinity: [1]`,
		refused: []string{"spec.patch.spec.externalTrafficPolicy", "spec.patch.spec.sessionAffinity"},
	},
	{
		name: "an expression that does not compile is refused with the CEL error",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListPatch
metadata: {name: bad-cel, namespace: NS}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  match: findAllCIDR(.self)
  patch:
    metadata:
      annotations:
        a: join(.cidr, ",")`,
		refused: []string{"spec.match", "findAllCIDR", "spec.patch.metadata.annotations.a", "undeclared reference"},
	},
	{
		name: "an expression whose result is not what the field needs is refused",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListPatch
metadata: {name: bad-result, namespace: NS}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  match: '"yes"'
  patch:
    metadata: {labels: {a: '"b"'}}`,
		refused: []string{"spec.match", "evaluates to a string, not a boolean"},
	},
	{
		name: "an expression that cannot fit the cost limit is refused",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListPatch
metadata: {name: too-costly, namespace: NS}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  patch:
    metadata:
      annotations:
        a: '[1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20].map(x, [x,x,x,x,x,x,x,x,x,x].map(y, y + 1)).size() > 0 ? "x" : "y"'`,
		refused: []string{"spec.patch.metadata.annotations.a", "cost limit 300"},
	},
	{
		name: "a variable of a foreach is undeclared outside the foreach",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListGenerate
metadata: {name: item-without-foreach, namespace: NS}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  name: .item
  template:
    apiVersion: '"v1"'
    kind: '"ConfigMap"'`,
		refused: []string{"spec.name", "undeclared reference", "item"},
	},
	{
		name: "a generate object with a foreach may use its item and its index",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListGenerate
metadata: {name: foreach, namespace: NS}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  foreach: .self.spec.rules
  name: .self.metadata.name + "-" + string(.index)
  template:
    apiVersion: '"v1"'
    kind: '"ConfigMap"'
    data:
      host: .item.host`,
		warned: []string{"no Ingress matches yet"},
	},
	{
		name: "a namespaced generate object may not name another namespace",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListGenerate
metadata: {name: other-namespace, namespace: NS}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  namespace: '"kube-system"'
  name: .self.metadata.name
  template:
    apiVersion: '"v1"'
    kind: '"ConfigMap"'`,
		refused: []string{"spec.namespace", "its own namespace"},
	},
	{
		name: "a template may not set the namespace, the name or the owner of what it generates",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListGenerate
metadata: {name: template-namespace, namespace: NS}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  name: .self.metadata.name
  template:
    apiVersion: '"v1"'
    kind: '"ConfigMap"'
    metadata:
      namespace: '"kube-system"'
      name: '"x"'`,
		refused: []string{"spec.template.metadata.namespace", "spec.template.metadata.name"},
	},
	{
		name: "a namespaced generate object may not generate a cluster-scoped kind",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListGenerate
metadata: {name: cluster-scoped, namespace: NS}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  name: .self.metadata.name
  template:
    apiVersion: '"v1"'
    kind: '"Namespace"'`,
		refused: []string{"spec.template.kind", "ClusterAllowListGenerate"},
	},
	{
		name: "a template without a constant kind is refused",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: ClusterAllowListGenerate
metadata: {name: no-kind}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  name: .self.metadata.name
  template:
    apiVersion: '"v1"'`,
		refused: []string{"spec.template", "kind is required"},
	},
	{
		name: "an unknown field and a wrong type of a template are refused",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: ClusterAllowListGenerate
metadata: {name: template-fields}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  namespace: '"default"'
  name: .self.metadata.name
  template:
    apiVersion: '"v1"'
    kind: '"ConfigMap"'
    datas: {a: '"b"'}
    immutable: '"yes please"'
    binaryData: 5`,
		refused: []string{"spec.template.datas", "spec.template.binaryData"},
	},
	{
		name: "the schema of a custom resource is the one of its CRD",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: ClusterAllowListPatch
metadata: {name: crd-schema}
spec:
  targetRef: {apiVersion: ipam.runetes.dev/v1alpha1, kind: CIDRs}
  patch:
    spec:
      cidrz: ["'10.0.0.0/8'"]`,
		refused: []string{"spec.patch.spec.cidrz", "unknown field", "cidrs"},
	},
	{
		name: "a kind the API server does not serve yet is admitted with a warning",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: ClusterAllowListPatch
metadata: {name: late-crd}
spec:
  targetRef: {apiVersion: example.com/v1, kind: Widget}
  patch:
    spec: {anything: '"goes"'}`,
		warned: []string{"serves no Widget", "fields are not checked"},
	},
	{
		name: "a patch in mode Update with a revert that fits its kind is admitted",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListPatch
metadata: {name: update-ok, namespace: NS}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  mode: Update
  onRemoval: Revert
  patch:
    spec: {ingressClassName: '"nginx"'}
  revert:
    spec: {ingressClassName: dyn(null)}`,
	},
	{
		name: "a revert without mode Update is refused",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListPatch
metadata: {name: revert-in-apply, namespace: NS}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  patch:
    spec: {ingressClassName: '"nginx"'}
  revert:
    spec: {ingressClassName: dyn(null)}`,
		refused: []string{"revert", "only for mode Update"},
	},
	{
		name: "mode Update with onRemoval Revert and no revert is refused",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListPatch
metadata: {name: update-without-revert, namespace: NS}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  mode: Update
  onRemoval: Revert
  patch:
    spec: {ingressClassName: '"nginx"'}`,
		refused: []string{"revert", "what to take back"},
	},
	{
		name: "a revert that does not compile is refused, with its path",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: ClusterAllowListPatch
metadata: {name: revert-bad-cel}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  mode: Update
  onRemoval: Revert
  patch:
    spec: {ingressClassName: '"nginx"'}
  revert:
    spec: {ingressClassName: 'findAllCIDR(.self)'}`,
		refused: []string{"spec.revert.spec.ingressClassName", "findAllCIDR"},
	},
	{
		name: "a revert with a field its kind does not have is refused",
		object: `
apiVersion: ipam.runetes.dev/v1alpha1
kind: ClusterAllowListPatch
metadata: {name: revert-bad-field}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  mode: Update
  onRemoval: Revert
  patch:
    spec: {ingressClassName: '"nginx"'}
  revert:
    spec: {nonsense: dyn(null)}`,
		refused: []string{"spec.revert.spec.nonsense"},
	},
}

func TestAdmissionWebhookAdmitsAndRefuses(t *testing.T) {
	c, seen := admissionClient(t)
	ns := newTestNamespace(t, c, "adm")

	for _, tc := range admissionCases {
		t.Run(tc.name, func(t *testing.T) {
			obj := decodeObject(t, strings.ReplaceAll(tc.object, "NS", ns))
			obj.SetName(testID(obj.GetName())) // the API server is shared by the cases
			seen.take()

			err := c.Create(context.Background(), obj)

			if len(tc.refused) == 0 {
				require.NoError(t, err)
				t.Cleanup(func() { _ = c.Delete(context.Background(), obj) })
			} else {
				require.Error(t, err)
				assert.True(t, apierrors.IsInvalid(err), "refused as Invalid, got %v", err)
				for _, part := range tc.refused {
					assert.Contains(t, err.Error(), part)
				}
			}
			got := seen.take()
			for _, part := range tc.warned {
				assert.True(t, anyWarning(got, part), "no warning says %q in %q", part, got)
			}
		})
	}
}

// TestAdmissionWebhookReportsTheEveryProblemAtOnce verifies one refusal lists every mistake, so the
// author does not fix them one request at a time.
func TestAdmissionWebhookReportsEveryProblemAtOnce(t *testing.T) {
	c, _ := admissionClient(t)
	ns := newTestNamespace(t, c, "adm")
	obj := decodeObject(t, strings.ReplaceAll(`
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListGenerate
metadata: {name: many, namespace: NS}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  namespace: '"other"'
  match: findAllCIDR(.self)
  name: .self.metadata.name
  template:
    apiVersion: '"v1"'
    kind: '"ConfigMap"'
    datas: {}`, "NS", ns))

	err := c.Create(context.Background(), obj)

	require.Error(t, err)
	for _, part := range []string{"spec.namespace", "spec.match", "spec.template.datas"} {
		assert.Contains(t, err.Error(), part)
	}
}

// TestAdmissionWebhookDryRunsAgainstTheMatchingTargets verifies the objects rendered against the
// targets that exist are dry-run applied, and what the API server refuses is a warning: the target
// may change, the controller checks again at each reconcile.
func TestAdmissionWebhookDryRunsAgainstTheMatchingTargets(t *testing.T) {
	c, seen := admissionClient(t)
	ns := newTestNamespace(t, c, "adm")
	newIngress(t, c, ns, "web", ns, nil)

	t.Run("a patch the API server refuses is admitted with its message as a warning", func(t *testing.T) {
		obj := decodeObject(t, strings.ReplaceAll(`
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListPatch
metadata: {name: bad-value, namespace: NS}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  patch:
    spec:
      ingressClassName: '"Not A Valid Name"'`, "NS", ns))
		seen.take()

		require.NoError(t, c.Create(context.Background(), obj))
		t.Cleanup(func() { _ = c.Delete(context.Background(), obj) })

		got := seen.take()
		assert.True(t, anyWarning(got, "dry-run apply to Ingress "+ns+"/web"), "%q", got)
		assert.True(t, anyWarning(got, "ingressClassName"), "the API server's message is kept: %q", got)
		assert.False(t, anyWarning(got, "no Ingress matches yet"))
	})

	t.Run("a patch the API server accepts raises no warning, and changes nothing", func(t *testing.T) {
		obj := decodeObject(t, strings.ReplaceAll(`
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListPatch
metadata: {name: good-value, namespace: NS}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  patch:
    metadata:
      annotations:
        nginx.ingress.kubernetes.io/whitelist-source-range: '"10.0.0.0/8"'`, "NS", ns))
		seen.take()

		require.NoError(t, c.Create(context.Background(), obj))
		t.Cleanup(func() { _ = c.Delete(context.Background(), obj) })

		assert.Empty(t, seen.take())
		assert.Empty(t, getIngress(t, c, ns, "web").Annotations, "a dry-run writes nothing")
	})

	t.Run("a template the API server refuses is admitted with a warning", func(t *testing.T) {
		obj := decodeObject(t, strings.ReplaceAll(`
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListGenerate
metadata: {name: bad-config, namespace: NS}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  name: '"Bad_Name"'
  template:
    apiVersion: '"v1"'
    kind: '"ConfigMap"'`, "NS", ns))
		seen.take()

		require.NoError(t, c.Create(context.Background(), obj))
		t.Cleanup(func() { _ = c.Delete(context.Background(), obj) })

		got := seen.take()
		assert.True(t, anyWarning(got, "dry-run apply of ConfigMap"), "%q", got)
		assert.True(t, anyWarning(got, "Bad_Name"), "%q", got)
	})

	t.Run("a namespaced patch never reaches a cluster-scoped object", func(t *testing.T) {
		obj := decodeObject(t, strings.ReplaceAll(`
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListPatch
metadata: {name: namespaces, namespace: NS}
spec:
  targetRef: {apiVersion: v1, kind: Namespace}
  patch:
    metadata:
      labels:
        "Not A Valid Key!": '"x"'`, "NS", ns))
		seen.take()

		require.NoError(t, c.Create(context.Background(), obj))
		t.Cleanup(func() { _ = c.Delete(context.Background(), obj) })

		got := seen.take()
		assert.False(t, anyWarning(got, "dry-run apply"), "the Namespaces are not objects of the namespace: %q", got)
		assert.True(t, anyWarning(got, "no Namespace matches yet"), "%q", got)
	})

	t.Run("a patch targets only its own namespace", func(t *testing.T) {
		other := newTestNamespace(t, c, "adm-other")
		newIngress(t, c, other, "elsewhere", other, nil)
		obj := decodeObject(t, strings.ReplaceAll(`
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListPatch
metadata: {name: scoped, namespace: NS}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  match: .self.metadata.name == "elsewhere"
  patch:
    spec:
      ingressClassName: '"Not A Valid Name"'`, "NS", ns))
		seen.take()

		require.NoError(t, c.Create(context.Background(), obj))
		t.Cleanup(func() { _ = c.Delete(context.Background(), obj) })

		got := seen.take()
		assert.False(t, anyWarning(got, other), "the Ingress of another namespace is never rendered nor dry-run: %q", got)
		assert.True(t, anyWarning(got, "no Ingress matches yet"), "%q", got)
	})
}

// TestAdmissionWebhookLetsAnUnchangedSpecThrough verifies an object that is invalid now (what it
// targeted is gone, or the rules changed) can still be labelled and deleted, and that a change of
// the spec is checked.
func TestAdmissionWebhookLetsAnUnchangedSpecThrough(t *testing.T) {
	c, _ := admissionClient(t)
	ns := newTestNamespace(t, c, "adm")
	obj := &ipamv1alpha1.AllowListPatch{
		ObjectMeta: metav1.ObjectMeta{Name: "update", Namespace: ns},
		Spec: ipamv1alpha1.AllowListPatchSpec{
			AllowListTargeting: ipamv1alpha1.AllowListTargeting{TargetRef: ipamv1alpha1.TargetRef{APIVersion: "networking.k8s.io/v1", Kind: "Ingress"}},
			Patch:              rawJSON(`{"metadata":{"labels":{"a":"\"b\""}}}`),
		},
	}
	require.NoError(t, c.Create(context.Background(), obj))

	obj.Labels = map[string]string{"team": "net"}
	require.NoError(t, c.Update(context.Background(), obj), "a change outside the spec")

	obj.Spec.Match = "findAllCIDR(.self)"
	err := c.Update(context.Background(), obj)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "spec.match")

	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj))
	obj.Spec.Patch = rawJSON(`{"spec":{"rulez":[]}}`)
	err = c.Update(context.Background(), obj)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "spec.patch.spec.rulez")
}

// TestAdmissionWebhookDoesNotBlockTheStatus verifies the controller's own status writes are never
// sent to the webhook: its rules cover the main resource only, so a webhook that is down cannot
// stop the controller from reporting.
func TestAdmissionWebhookDoesNotBlockTheStatus(t *testing.T) {
	c, _ := admissionClient(t)
	ns := newTestNamespace(t, c, "adm")
	obj := &ipamv1alpha1.AllowListPatch{
		ObjectMeta: metav1.ObjectMeta{Name: "status", Namespace: ns},
		Spec: ipamv1alpha1.AllowListPatchSpec{
			AllowListTargeting: ipamv1alpha1.AllowListTargeting{TargetRef: ipamv1alpha1.TargetRef{APIVersion: "networking.k8s.io/v1", Kind: "Ingress"}},
			Patch:              rawJSON(`{"metadata":{"labels":{"a":"\"b\""}}}`),
		},
	}
	require.NoError(t, c.Create(context.Background(), obj))
	for _, rule := range webhookConfiguration().Webhooks[0].Rules {
		assert.NotContains(t, strings.Join(rule.Resources, ","), "/status")
	}
	obj.Status.MatchedTargets = 1
	assert.NoError(t, c.Status().Update(context.Background(), obj))
}

// parityInvalidTwins are the samples of config/samples/parity, broken the way a user breaks them:
// the CEL function findAllCIDRS misspelt.
func TestAdmissionWebhookRefusesTheInvalidTwinOfEachParitySample(t *testing.T) {
	c, seen := admissionClient(t)
	files, err := filepath.Glob(filepath.Join("..", "..", "config", "samples", "parity", "*.yaml"))
	require.NoError(t, err)
	require.Len(t, files, 8)

	for _, file := range files {
		raw, err := os.ReadFile(file)
		require.NoError(t, err)
		ns := newTestNamespace(t, c, "adm")

		t.Run(filepath.Base(file)+" is admitted", func(t *testing.T) {
			obj := parityObject(t, string(raw), ns)
			seen.take()
			require.NoError(t, c.Create(context.Background(), obj), "the sample is valid: the docs show it")
			t.Cleanup(func() { _ = c.Delete(context.Background(), obj) })
		})

		t.Run(filepath.Base(file)+" is refused once findAllCIDRS is misspelt", func(t *testing.T) {
			obj := parityObject(t, strings.ReplaceAll(string(raw), "findAllCIDRS(", "findAllCIDR("), ns)
			err := c.Create(context.Background(), obj)
			require.Error(t, err)
			assert.True(t, apierrors.IsInvalid(err), "%v", err)
			assert.Contains(t, err.Error(), "findAllCIDR")
			assert.Contains(t, err.Error(), "spec.")
		})
	}
}

func parityObject(t *testing.T, src, ns string) client.Object {
	t.Helper()
	obj := decodeObject(t, src)
	obj.SetName(testID(obj.GetName()))
	if _, namespaced := obj.(*ipamv1alpha1.AllowListGenerate); namespaced || isNamespacedPatch(obj) {
		obj.SetNamespace(ns)
	}
	return obj
}

func isNamespacedPatch(o client.Object) bool {
	_, ok := o.(*ipamv1alpha1.AllowListPatch)
	return ok
}

// TestAdmissionHandlerRefusesAnObjectThatIsNotOurs verifies the handler answers a review of another
// kind with an error, not an admission: the rules of the webhook never send it one.
func TestAdmissionHandlerRefusesAnObjectThatIsNotOurs(t *testing.T) {
	h := generic.NewAdmissionHandler(generic.NewValidator(generic.ValidatorConfig{}), nil)
	req := webhookRequest(admissionv1.Create, metav1.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"})

	resp := h.Handle(context.Background(), req)

	assert.False(t, resp.Allowed)
	assert.EqualValues(t, 400, resp.Result.Code)

	req.Operation = admissionv1.Delete
	assert.True(t, h.Handle(context.Background(), req).Allowed, "a delete is never refused")
}
