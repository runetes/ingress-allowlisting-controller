package generic_test

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	dcrbuilder "github.com/runetes/dynamic-controller-runtime/pkg/builder"
	dcrreconcile "github.com/runetes/dynamic-controller-runtime/pkg/reconcile"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

const waitTimeout = 30 * time.Second

func init() { ctrl.SetLogger(logr.Discard()) }

// startEnv starts an API server with the CRDs of the controller. Without the envtest binaries
// (KUBEBUILDER_ASSETS) the test is skipped, except in CI (RUN_INTEGRATION_TESTS=true), where a
// missing binary must not turn into a silently green run.
func startEnv(t *testing.T) *rest.Config {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		if os.Getenv("RUN_INTEGRATION_TESTS") == "true" {
			t.Fatal("KUBEBUILDER_ASSETS is not set: install the envtest binaries (make envtest)")
		}
		t.Skip("KUBEBUILDER_ASSETS is not set: run `make envtest` and export it to run the envtest tests")
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{"../../config/crd/bases"}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, env.Stop()) })
	return cfg
}

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, ipamv1alpha1.AddToScheme(scheme))
	return scheme
}

// startSupervisor runs a controller-runtime manager with the Supervisor on cfg until the test ends.
func startSupervisor(t *testing.T, cfg *rest.Config, opts generic.Options) (*generic.Supervisor, client.Client) {
	t.Helper()
	scheme := testScheme(t)
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:     scheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: new(true)},
	})
	require.NoError(t, err)
	sup, err := generic.Setup(mgr, opts)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done)
	})
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	return sup, c
}

// recorder is a Factory whose reconcilers record what happens to them. Safe for concurrent use.
type recorder struct {
	mu         sync.Mutex
	builds     map[string][]int64 // object -> generations built, in order
	objects    map[string]generic.Object
	reconciled map[string]map[string]bool // object -> targets reconciled
	cleaned    map[string]int             // object -> Cleanup calls
	failFrom   int64                      // Factory fails for generations from this one, when > 0
}

func newRecorder() *recorder {
	return &recorder{builds: map[string][]int64{}, objects: map[string]generic.Object{}, reconciled: map[string]map[string]bool{}, cleaned: map[string]int{}}
}

func idOf(obj generic.Object) string { return fmt.Sprintf("%s/%s", obj.Kind, obj.Key) }

func (r *recorder) factory(obj generic.Object, _ *dcrbuilder.Builder) (dcrreconcile.Reconciler, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failFrom > 0 && obj.Generation >= r.failFrom {
		return nil, fmt.Errorf("refused generation %d", obj.Generation)
	}
	r.builds[idOf(obj)] = append(r.builds[idOf(obj)], obj.Generation)
	r.objects[idOf(obj)] = obj
	return &recording{r: r, obj: obj}, nil
}

func (r *recorder) buildsOf(id string) []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int64(nil), r.builds[id]...)
}

func (r *recorder) objectOf(id string) generic.Object {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.objects[id]
}

func (r *recorder) hasReconciled(id, target string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reconciled[id][target]
}

func (r *recorder) cleanups(id string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cleaned[id]
}

type recording struct {
	r   *recorder
	obj generic.Object
}

func (g *recording) Reconcile(_ context.Context, req dcrreconcile.Request) (dcrreconcile.Result, error) {
	g.r.mu.Lock()
	defer g.r.mu.Unlock()
	id := idOf(g.obj)
	if g.r.reconciled[id] == nil {
		g.r.reconciled[id] = map[string]bool{}
	}
	g.r.reconciled[id][req.Name] = true
	return dcrreconcile.Result{}, nil
}

func (g *recording) Cleanup(_ context.Context, obj generic.Object) error {
	g.r.mu.Lock()
	defer g.r.mu.Unlock()
	g.r.cleaned[idOf(obj)]++
	return nil
}

// newPatch and newGenerate build the API objects of the four kinds for a target.
func newObject(kind generic.Kind, ns, name, apiVersion, targetKind string) client.Object {
	meta := metav1.ObjectMeta{Name: name}
	if kind.Namespaced() {
		meta.Namespace = ns
	}
	targeting := ipamv1alpha1.AllowListTargeting{TargetRef: ipamv1alpha1.TargetRef{APIVersion: apiVersion, Kind: targetKind}}
	patch := ipamv1alpha1.AllowListPatchSpec{AllowListTargeting: targeting}
	patch.Patch.Raw = []byte(`{"metadata":{"labels":{"x":"'y'"}}}`)
	common := ipamv1alpha1.AllowListGenerateCommon{AllowListTargeting: targeting, Name: "'n'"}
	common.Template.Raw = []byte(`{"apiVersion":"'v1'","kind":"'ConfigMap'"}`)
	switch kind {
	case generic.KindAllowListPatch:
		return &ipamv1alpha1.AllowListPatch{ObjectMeta: meta, Spec: patch}
	case generic.KindClusterAllowListPatch:
		return &ipamv1alpha1.ClusterAllowListPatch{ObjectMeta: meta, Spec: patch}
	case generic.KindAllowListGenerate:
		return &ipamv1alpha1.AllowListGenerate{ObjectMeta: meta, Spec: ipamv1alpha1.AllowListGenerateSpec{AllowListGenerateCommon: common}}
	default:
		return &ipamv1alpha1.ClusterAllowListGenerate{ObjectMeta: meta, Spec: ipamv1alpha1.ClusterAllowListGenerateSpec{AllowListGenerateCommon: common}}
	}
}

func newNamespace(t *testing.T, c client.Client, name string) {
	t.Helper()
	require.NoError(t, c.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}))
}

func createCRD(t *testing.T, cfg *rest.Config, group, kind, plural string) {
	t.Helper()
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: plural + "." + group},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: group,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: kind, Plural: plural, ListKind: kind + "List", Singular: plural},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: new(true),
				}},
			}},
		},
	}
	_, err := envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{CRDs: []*apiextensionsv1.CustomResourceDefinition{crd}})
	require.NoError(t, err)
}

func keyOf(o client.Object) types.NamespacedName { return client.ObjectKeyFromObject(o) }
