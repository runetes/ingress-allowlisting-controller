package generic_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

// inParallel runs f for each of 0..n-1 at once and fails the test on the first error.
func inParallel(t *testing.T, n int, f func(i int) error) {
	t.Helper()
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = f(i)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		require.NoError(t, err, "object %d", i)
	}
}

// watchesPerResource sums the watches of the informers by resource name.
func watchesPerResource(sup *generic.Supervisor) map[string]int {
	out := map[string]int{}
	for _, info := range sup.Informers() {
		out[info.GVR.Resource] += info.Watches
	}
	return out
}

// awaitWatches waits until the informers hold want watches per resource: a controller registers
// at once but acquires its informer once it starts, and a replacement holds both for a moment.
func awaitWatches(t *testing.T, sup *generic.Supervisor, want map[string]int) {
	t.Helper()
	require.Eventually(t, func() bool { return assert.ObjectsAreEqual(want, watchesPerResource(sup)) },
		waitTimeout, 20*time.Millisecond, "watches per resource: want %v, have %v", want, watchesPerResource(sup))
}

func conditionOf(t *testing.T, c client.Client, obj client.Object, condType string) *metav1.Condition {
	t.Helper()
	require.NoError(t, c.Get(context.Background(), keyOf(obj), obj))
	var conditions []metav1.Condition
	switch o := obj.(type) {
	case *ipamv1alpha1.AllowListPatch:
		conditions = o.Status.Conditions
	case *ipamv1alpha1.ClusterAllowListPatch:
		conditions = o.Status.Conditions
	case *ipamv1alpha1.AllowListGenerate:
		conditions = o.Status.Conditions
	case *ipamv1alpha1.ClusterAllowListGenerate:
		conditions = o.Status.Conditions
	}
	return apimeta.FindStatusCondition(conditions, condType)
}

// Twenty objects of the four kinds, on two target kinds, are created, edited and deleted at once.
// Each gets its own controller, starts on creation, is replaced once by the edit (the status
// writes of the Supervisor must not rebuild it) and is gone with the object, and the informers
// stop with the last controller.
func TestTwentyObjectsCreatedEditedAndDeletedConcurrently(t *testing.T) {
	cfg := startEnv(t)
	rec := newRecorder()
	sup, c := startSupervisor(t, cfg, generic.Options{Factory: rec.factory})
	ctx := context.Background()
	newNamespace(t, c, "ns")

	targets := []struct{ apiVersion, kind string }{{"v1", "ConfigMap"}, {"v1", "Secret"}}
	const n = 20
	objs := make([]client.Object, n)
	ids := make([]string, n)
	for i := range n {
		kind := generic.Kinds[i%len(generic.Kinds)]
		target := targets[i%len(targets)]
		objs[i] = newObject(kind, "ns", fmt.Sprintf("o%02d", i), target.apiVersion, target.kind)
		ids[i] = fmt.Sprintf("%s/%s", kind, keyOf(objs[i]))
	}

	inParallel(t, n, func(i int) error { return c.Create(ctx, objs[i]) })
	require.Eventually(t, func() bool { return len(sup.Running()) == n }, waitTimeout, 20*time.Millisecond, "a controller per object")
	awaitWatches(t, sup, map[string]int{"configmaps": n / 2, "secrets": n / 2}) // one informer per target kind, held by each controller

	// The controllers work: each reconciles the targets of its own kind.
	require.NoError(t, c.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: "ns"}}))
	require.NoError(t, c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: "ns"}}))
	for i := range n {
		target := map[string]string{"ConfigMap": "cm", "Secret": "secret"}[targets[i%len(targets)].kind]
		require.Eventually(t, func() bool { return rec.hasReconciled(ids[i], target) }, waitTimeout, 20*time.Millisecond, "%s reconciles %s", ids[i], target)
	}

	// What the reconciler is handed describes the object.
	patch, generate := rec.objectOf(ids[0]), rec.objectOf(ids[2])
	assert.Equal(t, generic.KindAllowListPatch, patch.Kind)
	assert.Equal(t, schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, patch.Target)
	assert.NotNil(t, patch.Patch)
	assert.Nil(t, patch.Generate)
	assert.Equal(t, "'n'", generate.Generate.Name)
	assert.Empty(t, generate.Generate.Namespace)
	assert.Nil(t, generate.Patch)
	assert.Equal(t, objs[0].GetUID(), patch.UID)
	assert.NotNil(t, patch.Deps.Dynamic)
	assert.NotNil(t, patch.Deps.Events)
	assert.NotNil(t, patch.Deps.Client)

	inParallel(t, n, func(i int) error {
		return retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := c.Get(ctx, keyOf(objs[i]), objs[i]); err != nil {
				return err
			}
			return c.Patch(ctx, objs[i], client.RawPatch(client.Merge.Type(), []byte(`{"spec":{"targetRef":{"selector":{"matchLabels":{"edited":"true"}}}}}`)))
		})
	})
	require.Eventually(t, func() bool {
		running := sup.Running()
		if len(running) != n {
			return false
		}
		for _, r := range running {
			if r.Generation != 2 {
				return false
			}
		}
		return true
	}, waitTimeout, 20*time.Millisecond, "every controller replaced by the edit")
	for _, id := range ids {
		assert.Equal(t, []int64{1, 2}, rec.buildsOf(id), "%s is built at creation and once for the edit", id)
	}
	awaitWatches(t, sup, map[string]int{"configmaps": n / 2, "secrets": n / 2}) // a replacement keeps the informers

	inParallel(t, n, func(i int) error { return client.IgnoreNotFound(c.Delete(ctx, objs[i])) })
	require.Eventually(t, func() bool { return len(sup.Running()) == 0 }, waitTimeout, 20*time.Millisecond, "no controller left")
	require.Eventually(t, func() bool { return len(sup.Informers()) == 0 }, waitTimeout, 20*time.Millisecond, "informers: %v", sup.Informers())
	for _, id := range ids {
		assert.Equal(t, 1, rec.cleanups(id), "%s is cleaned up once", id)
	}
}

func TestFailedBuildLeavesThePreviousControllerRunning(t *testing.T) {
	cfg := startEnv(t)
	rec := newRecorder()
	sup, c := startSupervisor(t, cfg, generic.Options{Factory: rec.factory})
	ctx := context.Background()
	obj := newObject(generic.KindClusterAllowListPatch, "", "p", "v1", "ConfigMap")
	require.NoError(t, c.Create(ctx, obj))
	require.Eventually(t, func() bool { return len(sup.Running()) == 1 }, waitTimeout, 20*time.Millisecond)

	rec.mu.Lock()
	rec.failFrom = 2
	rec.mu.Unlock()
	require.NoError(t, c.Patch(ctx, obj, client.RawPatch(client.Merge.Type(), []byte(`{"spec":{"onRemoval":"Revert"}}`))))

	// The Supervisor retries with backoff; the generation 1 controller serves meanwhile.
	time.Sleep(300 * time.Millisecond)
	running := sup.Running()
	require.Len(t, running, 1)
	assert.EqualValues(t, 1, running[0].Generation)

	rec.mu.Lock()
	rec.failFrom = 0
	rec.mu.Unlock()
	require.Eventually(t, func() bool {
		running := sup.Running()
		return len(running) == 1 && running[0].Generation == 2
	}, waitTimeout, 20*time.Millisecond, "the retry replaces it once the factory accepts the spec")
}

func TestObjectOfAKindWithALegacyWriterIsNotStarted(t *testing.T) {
	cfg := startEnv(t)
	rec := newRecorder()
	sup, c := startSupervisor(t, cfg, generic.Options{Factory: rec.factory, Legacy: generic.LegacyWriters{Ingress: true}})
	ctx := context.Background()
	newNamespace(t, c, "ns")

	legacy := newObject(generic.KindAllowListPatch, "ns", "ingresses", "networking.k8s.io/v1", "Ingress")
	free := newObject(generic.KindAllowListPatch, "ns", "policies", "networking.k8s.io/v1", "NetworkPolicy")
	require.NoError(t, c.Create(ctx, legacy))
	require.NoError(t, c.Create(ctx, free))

	require.Eventually(t, func() bool {
		cond := conditionOf(t, c, legacy, ipamv1alpha1.ConditionLegacyWriterActive)
		return cond != nil && cond.Status == metav1.ConditionTrue
	}, waitTimeout, 20*time.Millisecond, "LegacyWriterActive")
	require.Eventually(t, func() bool { return len(sup.Running()) == 1 }, waitTimeout, 20*time.Millisecond)
	assert.Equal(t, "allowlistpatch.ns.policies", sup.Running()[0].Controller, "only the kind without a legacy writer starts")
	assert.Empty(t, rec.buildsOf("AllowListPatch/ns/ingresses"))
	assert.Nil(t, conditionOf(t, c, free, ipamv1alpha1.ConditionLegacyWriterActive))
	awaitWatches(t, sup, map[string]int{"networkpolicies": 1}) // no informer for the legacy kind
}

func TestObjectOfAKindTheClusterDoesNotServeStartsOnceItDoes(t *testing.T) {
	cfg := startEnv(t)
	rec := newRecorder()
	sup, c := startSupervisor(t, cfg, generic.Options{Factory: rec.factory, KindNotFoundRetry: 100 * time.Millisecond})
	ctx := context.Background()
	newNamespace(t, c, "ns")

	obj := newObject(generic.KindAllowListPatch, "ns", "late", "example.test/v1", "Widget")
	require.NoError(t, c.Create(ctx, obj))
	require.Eventually(t, func() bool {
		cond := conditionOf(t, c, obj, ipamv1alpha1.ConditionKindNotFound)
		return cond != nil && cond.Status == metav1.ConditionTrue
	}, waitTimeout, 20*time.Millisecond, "KindNotFound")
	assert.Empty(t, sup.Running())

	createCRD(t, cfg, "example.test", "Widget", "widgets")
	require.Eventually(t, func() bool { return len(sup.Running()) == 1 }, waitTimeout, 20*time.Millisecond, "started once the CRD exists")
	require.Eventually(t, func() bool {
		return conditionOf(t, c, obj, ipamv1alpha1.ConditionKindNotFound) == nil
	}, waitTimeout, 20*time.Millisecond, "KindNotFound cleared")
}

func TestLegacyWritersActive(t *testing.T) {
	legacy := generic.LegacyWriters{Ingress: true, Gateway: true, NetworkPolicy: true, Service: true, HTTPRoute: true}
	for _, gvk := range []schema.GroupVersionKind{
		{Group: "networking.k8s.io", Version: "v1", Kind: "Ingress"},
		{Group: "networking.k8s.io", Version: "v1", Kind: "NetworkPolicy"},
		{Version: "v1", Kind: "Service"},
		{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "Gateway"},
		{Group: "gateway.networking.k8s.io", Version: "v1beta1", Kind: "HTTPRoute"},
	} {
		assert.True(t, legacy.Active(gvk), gvk.String())
		assert.False(t, generic.LegacyWriters{}.Active(gvk), "%s without its flag", gvk)
	}
	for _, gvk := range []schema.GroupVersionKind{
		{Version: "v1", Kind: "ConfigMap"},
		{Group: "other.example", Version: "v1", Kind: "Ingress"},
		{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "GatewayClass"},
	} {
		assert.False(t, legacy.Active(gvk), gvk.String())
	}
}
