package generic_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

// The parity tests run the scenario of a test of a hard-coded writer through the generic path: the
// sample of config/samples/parity, a real API server and the patch controller. The ingress-nginx
// writer's scenarios are here (P1-P6): the in-place rules (P2-P6) are the same for every kind.

// TestParityIngressWhitelist is P1 (ingress_controller_test.go, TestReconcileIngress and
// TestReconcileIngressWithClusterCIDR): the allowlist annotation is the comma-joined CIDRs of
// every group named in both annotations, sorted and de-duplicated.
func TestParityIngressWhitelist(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "p1")
	cluster := testID("akamai")
	setCIDRs(t, c, ns, "office", "192.168.0.0/16", "10.0.0.0/8")
	setClusterCIDRs(t, c, cluster, "23.0.0.0/12", "10.0.0.0/8")
	newIngress(t, c, ns, "web", ns, map[string]string{groupAnnotation: "office", clusterGroupAnnotation: cluster})
	newIngress(t, c, ns, "plain", ns, nil)
	startController(t, generic.Options{})

	create(t, c, loadSample(t, "ingress-whitelist.yaml", ns))

	awaitWhitelist(t, c, ns, "web", "10.0.0.0/8,192.168.0.0/16,23.0.0.0/12")
	assert.Empty(t, whitelistOf(t, c, ns, "plain"), "an Ingress that names no group is not touched")
}

// TestParityNoopUpdate is P2 (writers/noop_update_test.go, ingress_controller_test.go,
// TestReconcileIngressSkipsUpdateWhenUnchanged): a reconcile that finds the value in place writes
// nothing, so a write cannot retrigger its own watch.
func TestParityNoopUpdate(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "p2")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	newIngress(t, c, ns, "web", ns, map[string]string{groupAnnotation: "office"})
	run := startController(t, generic.Options{})
	patch := loadSample(t, "ingress-whitelist.yaml", ns)
	create(t, c, patch)
	awaitWhitelist(t, c, ns, "web", "10.0.0.0/8")
	// The annotation is written before the status that records it: wait for that last write, which
	// belongs to the apply, not to the reconcile this test provokes.
	awaitStatus(t, c, patch.Name, "web is recorded", func(s ipamv1alpha1.AllowListPatchStatus) bool { return len(s.Patched) == 1 })
	awaitStable(t, c, patch.Name)
	mark := run.reqs.mark()

	// Something unrelated changes on the Ingress: the controller looks at it again.
	ing := getIngress(t, c, ns, "web")
	ing.Labels["unrelated"] = "change"
	require.NoError(t, c.Update(context.Background(), ing))
	awaitRead(t, run.reqs, mark, ingressPath(ns, "web"))

	assert.Empty(t, run.reqs.writesSince(mark), "the value is in place: nothing is written")
}

// TestParityCIDRsChangeEnqueues is P3 (watch_mappers_test.go): a change of a CIDRs or ClusterCIDRs
// object reconciles the targets that name it, and only those.
func TestParityCIDRsChangeEnqueues(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "p3")
	cluster := testID("akamai")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	setCIDRs(t, c, ns, "other", "172.16.0.0/12")
	setClusterCIDRs(t, c, cluster, "23.0.0.0/12")
	newIngress(t, c, ns, "web", ns, map[string]string{groupAnnotation: "office", clusterGroupAnnotation: cluster})
	newIngress(t, c, ns, "elsewhere", ns, map[string]string{groupAnnotation: "other"})
	run := startController(t, generic.Options{})
	create(t, c, loadSample(t, "ingress-whitelist.yaml", ns))
	awaitWhitelist(t, c, ns, "web", "10.0.0.0/8,23.0.0.0/12")
	awaitWhitelist(t, c, ns, "elsewhere", "172.16.0.0/12")

	setCIDRs(t, c, ns, "office", "10.0.0.0/8", "192.168.0.0/16")
	awaitWhitelist(t, c, ns, "web", "10.0.0.0/8,192.168.0.0/16,23.0.0.0/12")

	setClusterCIDRs(t, c, cluster, "23.0.0.0/12", "2.0.0.0/8")
	awaitWhitelist(t, c, ns, "web", "10.0.0.0/8,192.168.0.0/16,2.0.0.0/8,23.0.0.0/12")

	mark := run.reqs.mark()
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	awaitWhitelist(t, c, ns, "web", "10.0.0.0/8,2.0.0.0/8,23.0.0.0/12")
	assert.Zero(t, run.reqs.readsSince(mark, ingressPath(ns, "elsewhere")), "an Ingress that does not name the CIDRs object is not reconciled")
}

// TestParityMissingGroupEventAndMetric is P4 (metrics_series_test.go, events_helpers_test.go): a
// missing group is an AllowlistGroupNotFound Warning Event on the target and a missing_cidrs
// series, which is forgotten when the target is deleted. The allowlist is the deny-all CIDR, never
// empty.
func TestParityMissingGroupEventAndMetric(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "p4")
	ing := newIngress(t, c, ns, "web", ns, map[string]string{groupAnnotation: "nobody"})
	startController(t, generic.Options{})
	create(t, c, loadSample(t, "ingress-whitelist.yaml", ns))

	awaitWhitelist(t, c, ns, "web", "127.0.0.2/32")
	eventually(t, "the AllowlistGroupNotFound Event", func() error {
		evs := eventsOf(t, c, ns, "web", "AllowlistGroupNotFound")
		if len(evs) == 0 {
			return &mismatch{got: "no Event", want: "an Event"}
		}
		assert.Equal(t, corev1.EventTypeWarning, evs[0].Type)
		return nil
	})
	assert.Equal(t, 1, missingGroupSeries(t, ns))

	require.NoError(t, c.Delete(context.Background(), ing))
	eventually(t, "the series of the deleted Ingress is forgotten", func() error {
		if n := missingGroupSeries(t, ns); n != 0 {
			return &mismatch{got: "series", want: "none"}
		}
		return nil
	})
}

// TestParityAnnotationRemovalRetains is P5 (annotation_removal_test.go): an Ingress that loses its
// group annotation keeps the allowlist it had (onRemoval: Retain), and is no longer tracked.
func TestParityAnnotationRemovalRetains(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "p5")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	newIngress(t, c, ns, "web", ns, map[string]string{groupAnnotation: "office"})
	run := startController(t, generic.Options{})
	patch := loadSample(t, "ingress-whitelist.yaml", ns)
	create(t, c, patch)
	awaitWhitelist(t, c, ns, "web", "10.0.0.0/8")
	awaitStatus(t, c, patch.Name, "web is patched", func(s ipamv1alpha1.AllowListPatchStatus) bool { return len(s.Patched) == 1 })
	mark := run.reqs.mark()

	ing := getIngress(t, c, ns, "web")
	delete(ing.Annotations, groupAnnotation)
	require.NoError(t, c.Update(context.Background(), ing))
	awaitRead(t, run.reqs, mark, ingressPath(ns, "web"))

	assert.Equal(t, "10.0.0.0/8", whitelistOf(t, c, ns, "web"), "the value stays in place")
	awaitStatus(t, c, patch.Name, "web is not tracked any more", func(s ipamv1alpha1.AllowListPatchStatus) bool { return len(s.Patched) == 0 && s.MatchedTargets == 0 })
}

// TestParityDeletingTargetSkipped is P6 (deleting_routes_test.go): an object being deleted is not
// written.
func TestParityDeletingTargetSkipped(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "p6")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	ing := newIngress(t, c, ns, "web", ns, map[string]string{groupAnnotation: "office"})
	ing.Finalizers = []string{"test/hold"}
	require.NoError(t, c.Update(context.Background(), ing))
	t.Cleanup(func() {
		got := getIngress(t, c, ns, "web")
		got.Finalizers = nil
		_ = c.Update(context.Background(), got)
	})
	require.NoError(t, c.Delete(context.Background(), ing))
	run := startController(t, generic.Options{})
	mark := run.reqs.mark()

	create(t, c, loadSample(t, "ingress-whitelist.yaml", ns))

	awaitRead(t, run.reqs, mark, ingressPath(ns, "web"))
	got := getIngress(t, c, ns, "web")
	assert.NotNil(t, got.DeletionTimestamp, "precondition: the Ingress is being deleted")
	assert.Empty(t, got.Annotations[whitelistAnnotation], "an object being deleted is not written")
	for _, w := range run.reqs.writesSince(mark) {
		assert.NotContains(t, w, "/ingresses/web", "no write to the Ingress being deleted")
	}
}

var _ = metav1.Now
