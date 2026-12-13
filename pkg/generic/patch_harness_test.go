package generic_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

// The patch controller tests share one API server: starting one per test would take longer than
// the tests. Every test works in a namespace of its own and deletes the cluster-scoped objects it
// creates, so a test never sees what another left.
var (
	sharedOnce sync.Once
	sharedEnv  *envtest.Environment
	sharedCfg  *rest.Config
	sharedErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	stopAdmission()
	if sharedEnv != nil {
		_ = sharedEnv.Stop()
	}
	os.Exit(code)
}

// sharedAPI returns the configuration of the API server shared by the tests, started on first use.
// Without the envtest binaries the test is skipped, except in CI, where that must fail.
func sharedAPI(t *testing.T) *rest.Config {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		if os.Getenv("RUN_INTEGRATION_TESTS") == "true" {
			t.Fatal("KUBEBUILDER_ASSETS is not set: install the envtest binaries (make envtest)")
		}
		t.Skip("KUBEBUILDER_ASSETS is not set: run `make envtest` and export it to run the envtest tests")
	}
	sharedOnce.Do(func() {
		sharedEnv = &envtest.Environment{CRDDirectoryPaths: []string{"../../config/crd/bases"}, ErrorIfCRDPathMissing: true}
		sharedCfg, sharedErr = sharedEnv.Start()
	})
	require.NoError(t, sharedErr)
	return sharedCfg
}

// requests records the requests a client sends, to tell reads from writes.
type requests struct {
	mu  sync.Mutex
	log []string // "METHOD path"
}

func (r *requests) record(req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log = append(r.log, req.Method+" "+req.URL.Path)
}

type countingTransport struct {
	next http.RoundTripper
	reqs *requests
}

func (c countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.reqs.record(req)
	return c.next.RoundTrip(req)
}

// mark is a position in the log: what came after it is what a step caused.
func (r *requests) mark() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.log)
}

// writesSince lists the writes (not GET or HEAD, which includes the watches) after mark.
func (r *requests) writesSince(mark int) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, l := range r.log[mark:] {
		if !strings.HasPrefix(l, "GET ") && !strings.HasPrefix(l, "HEAD ") {
			out = append(out, l)
		}
	}
	return out
}

// readsSince counts the GETs of exactly path after mark.
func (r *requests) readsSince(mark int, path string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, l := range r.log[mark:] {
		if l == "GET "+path {
			n++
		}
	}
	return n
}

// running is a controller manager with the patch controller, on the shared API server.
type running struct {
	sup    *generic.Supervisor
	reqs   *requests
	cancel context.CancelFunc
	done   chan error
	once   sync.Once
}

// stop stops the manager and waits for it.
func (r *running) stop(t *testing.T) {
	t.Helper()
	r.once.Do(func() {
		r.cancel()
		assert.NoError(t, <-r.done)
	})
}

// startController runs the controller (the real patch factory) until the test ends or stop is called.
func startController(t *testing.T, opts generic.Options) *running {
	t.Helper()
	return startControllerWith(t, sharedAPI(t), opts)
}

// startControllerWith runs the controller with the credentials of cfg.
func startControllerWith(t *testing.T, base *rest.Config, opts generic.Options) *running {
	t.Helper()
	cfg := rest.CopyConfig(base)
	reqs := &requests{}
	cfg.Wrap(func(next http.RoundTripper) http.RoundTripper { return countingTransport{next: next, reqs: reqs} })
	ctrl.SetLogger(logr.Discard())
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:     testScheme(t),
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: new(true)},
	})
	require.NoError(t, err)
	sup, err := generic.Setup(mgr, opts)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	run := &running{sup: sup, reqs: reqs, cancel: cancel, done: make(chan error, 1)}
	go func() { run.done <- mgr.Start(ctx) }()
	t.Cleanup(func() { run.stop(t) })
	return run
}

// apiClient is the test's own client, not counted.
func apiClient(t *testing.T) client.Client {
	t.Helper()
	c, err := client.New(sharedAPI(t), client.Options{Scheme: testScheme(t)})
	require.NoError(t, err)
	return c
}

// loadSample reads a sample of config/samples/parity into the patch object it holds, named
// uniquely so that the objects of two tests never collide, and scoped to the targets of one test
// by a label selector on `parity-test: <scope>`.
func loadSample(t *testing.T, file, scope string) *ipamv1alpha1.ClusterAllowListPatch {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "samples", "parity", file))
	require.NoError(t, err)
	p := &ipamv1alpha1.ClusterAllowListPatch{}
	require.NoError(t, yaml.UnmarshalStrict(raw, p), file)
	p.Name = scope + "-" + p.Name
	p.Spec.TargetRef.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"parity-test": scope}}
	return p
}

// create creates obj and deletes it when the test ends.
func create(t *testing.T, c client.Client, obj client.Object) {
	t.Helper()
	require.NoError(t, c.Create(context.Background(), obj))
	t.Cleanup(func() {
		if err := c.Delete(context.Background(), obj); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete %s: %v", client.ObjectKeyFromObject(obj), err)
		}
	})
}

// scopeLabels are the labels of the targets of a test.
func scopeLabels(scope string) map[string]string { return map[string]string{"parity-test": scope} }

// testID is a name that is unique in the shared API server.
var testIDs atomic.Int64

func testID(prefix string) string { return fmt.Sprintf("%s-%d", prefix, testIDs.Add(1)) }

// eventually polls until check returns no error, then fails with its last error.
func eventually(t *testing.T, what string, check func() error) {
	t.Helper()
	var last error
	deadline := time.Now().Add(waitTimeout)
	for time.Now().Before(deadline) {
		if last = check(); last == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s: %v", what, last)
}

// settle gives the controller time to act on what a step did when the step is expected to cause no
// write: the read of the target is the proof that it looked, the wait the one that it then did nothing.
func awaitRead(t *testing.T, reqs *requests, mark int, path string) {
	t.Helper()
	eventually(t, "the controller never read "+path, func() error {
		if reqs.readsSince(mark, path) == 0 {
			return fmt.Errorf("no read yet")
		}
		return nil
	})
	time.Sleep(500 * time.Millisecond)
}

func ingressPath(ns, name string) string {
	return "/apis/networking.k8s.io/v1/namespaces/" + ns + "/ingresses/" + name
}

// allEvents lists the Events of a namespace.
func allEvents(t *testing.T, c client.Client, ns string) []eventsv1.Event {
	t.Helper()
	var list eventsv1.EventList
	require.NoError(t, c.List(context.Background(), &list, client.InNamespace(ns)))
	return list.Items
}

// eventsOf lists the Events of reason about the named object.
func eventsOf(t *testing.T, c client.Client, ns, name, reason string) []eventsv1.Event {
	t.Helper()
	var out []eventsv1.Event
	for _, e := range allEvents(t, c, ns) {
		if e.Regarding.Name == name && e.Reason == reason {
			out = append(out, e)
		}
	}
	return out
}

// missingGroupSeries counts the missing_cidrs series of a namespace in the controller's registry.
func missingGroupSeries(t *testing.T, namespace string) int {
	t.Helper()
	families, err := metrics.Registry.Gather()
	require.NoError(t, err)
	n := 0
	for _, f := range families {
		if f.GetName() != "ingress_allowlisting_controller_missing_cidrs" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "namespace" && l.GetValue() == namespace {
					n++
				}
			}
		}
	}
	return n
}

// newTestNamespace creates a namespace of a unique name, and returns it.
func newTestNamespace(t *testing.T, c client.Client, prefix string) string {
	t.Helper()
	name := testID(prefix)
	require.NoError(t, c.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}))
	return name
}
