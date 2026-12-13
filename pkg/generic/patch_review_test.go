package generic_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

// TestCIDRsVariableIsCanonicalWhateverTheGroupOrder: .cidrs is sorted and de-duplicated by the
// engine, so the order of the groups in the annotation, and a CIDR that two groups share, reach
// neither the output nor the hash: nothing is written.
func TestCIDRsVariableIsCanonicalWhateverTheGroupOrder(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "canon")
	setCIDRs(t, c, ns, "a", "192.168.0.0/16", "10.0.0.0/8")
	setCIDRs(t, c, ns, "b", "10.0.0.0/8", "172.16.0.0/12")
	svc := newService(t, c, ns, "web", ns, corev1.ServiceTypeLoadBalancer, map[string]string{groupAnnotation: "a,b"}, nil)
	run := startController(t, generic.Options{})
	patch := loadSample(t, "service-source-ranges.yaml", ns)
	create(t, c, patch)
	want := []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"}
	awaitSourceRanges(t, ns, "web", want, func() *corev1.Service { return getService(t, c, ns, "web") })
	st := awaitStatus(t, c, patch.Name, "web is recorded", func(s ipamv1alpha1.AllowListPatchStatus) bool { return len(s.Patched) == 1 })
	awaitStable(t, c, patch.Name)
	version, mark := patchVersion(t, c, patch.Name), run.reqs.mark()

	got := getService(t, c, ns, svc.Name)
	got.Annotations[groupAnnotation] = "b,a"
	require.NoError(t, c.Update(context.Background(), got))

	awaitRead(t, run.reqs, mark, servicePath(ns, "web"))
	assert.Empty(t, run.reqs.writesSince(mark))
	assert.Equal(t, st.Patched[0].Hash, patchStatus(t, c, patch.Name).Patched[0].Hash)
	assert.Equal(t, version, patchVersion(t, c, patch.Name))
}

// TestMissingGroupOfATargetLeftAloneIsNotReported: the groups of a target are resolved before match
// and when decide, but a target left alone gets no Event and no series; one acted on does.
func TestMissingGroupOfATargetLeftAloneIsNotReported(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "quiet")
	missing := map[string]string{groupAnnotation: "nobody"}
	newService(t, c, ns, "internal", ns, corev1.ServiceTypeClusterIP, missing, nil) // when is false
	run := startController(t, generic.Options{})
	mark := run.reqs.mark()
	create(t, c, loadSample(t, "service-source-ranges.yaml", ns))
	awaitRead(t, run.reqs, mark, servicePath(ns, "internal"))

	assert.Empty(t, eventsOf(t, c, ns, "internal", "AllowlistGroupNotFound"), "a Service left alone is not reported")
	assert.Zero(t, missingGroupSeries(t, ns))

	newService(t, c, ns, "web", ns, corev1.ServiceTypeLoadBalancer, missing, nil)

	eventually(t, "the Event of the Service acted on", func() error {
		if len(eventsOf(t, c, ns, "web", "AllowlistGroupNotFound")) == 0 {
			return &mismatch{got: "no Event", want: "an Event"}
		}
		return nil
	})
	assert.Equal(t, 1, missingGroupSeries(t, ns), "the series of the one acted on only")
	assert.Empty(t, eventsOf(t, c, ns, "internal", "AllowlistGroupNotFound"))
}

// TestAWarningIsRecordedOnceWhileItDoesNotChange: a target that stays refused is reported when it
// starts, not at every reconcile.
func TestAWarningIsRecordedOnceWhileItDoesNotChange(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "dedupe")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	newIngress(t, c, ns, "web", ns, map[string]string{groupAnnotation: "office", whitelistAnnotation: "1.1.1.1/32"})
	run := startController(t, generic.Options{})
	patch := loadSample(t, "ingress-whitelist.yaml", ns)
	create(t, c, patch)
	eventually(t, "the conflict Event", func() error {
		if len(eventsOf(t, c, ns, "web", generic.ReasonPatchConflict)) == 0 {
			return &mismatch{got: "no Event", want: "an Event"}
		}
		return nil
	})
	awaitStable(t, c, patch.Name)

	for range 3 {
		mark := run.reqs.mark()
		ing := getIngress(t, c, ns, "web")
		ing.Labels["touch"] = strings.Repeat("x", mark%5+1)
		require.NoError(t, c.Update(context.Background(), ing))
		awaitRead(t, run.reqs, mark, ingressPath(ns, "web"))

		for _, w := range run.reqs.writesSince(mark) {
			assert.NotContains(t, w, "/events", "the same refusal is not reported again")
		}
	}
}

// TestRevertOnDeleteSkipsTargetsBeingDeleted: an object on its way out is not written, the cleanup
// of the patch included.
func TestRevertOnDeleteSkipsTargetsBeingDeleted(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "cleanup-deleting")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	newIngress(t, c, ns, "gone", ns, map[string]string{groupAnnotation: "office"})
	newIngress(t, c, ns, "stays", ns, map[string]string{groupAnnotation: "office"})
	run := startController(t, generic.Options{})
	patch := loadSample(t, "ingress-whitelist.yaml", ns)
	patch.Spec.OnRemoval = ipamv1alpha1.OnRemovalRevert
	create(t, c, patch)
	awaitWhitelist(t, c, ns, "gone", "10.0.0.0/8")
	awaitWhitelist(t, c, ns, "stays", "10.0.0.0/8")
	awaitStable(t, c, patch.Name)

	ing := getIngress(t, c, ns, "gone")
	ing.Finalizers = []string{"test/hold"}
	require.NoError(t, c.Update(context.Background(), ing))
	t.Cleanup(func() {
		got := getIngress(t, c, ns, "gone")
		got.Finalizers = nil
		_ = c.Update(context.Background(), got)
	})
	require.NoError(t, c.Delete(context.Background(), ing))
	mark := run.reqs.mark()

	require.NoError(t, c.Delete(context.Background(), patch))

	awaitWhitelist(t, c, ns, "stays", "")
	assert.Equal(t, "10.0.0.0/8", whitelistOf(t, c, ns, "gone"), "the Ingress being deleted keeps what it had")
	for _, w := range run.reqs.writesSince(mark) {
		assert.NotContains(t, w, "/ingresses/gone")
	}
}

// occurrences is how many times the Events hold the same warning was recorded: the recorder folds a
// repeat into the series of the Event it already holds.
func occurrences(evs []eventsv1.Event) int {
	n := 0
	for _, e := range evs {
		n++
		if e.Series != nil {
			n = int(e.Series.Count)
		}
	}
	return n
}

// TestAWarningIsRecordedAgainWhenTheTargetStoppedFailingInBetween: what is remembered of a refusal
// is forgotten when the target is left alone (when is false) or fails otherwise (when cannot be
// evaluated), so the same refusal after that is a new one.
func TestAWarningIsRecordedAgainWhenTheTargetStoppedFailingInBetween(t *testing.T) {
	for name, interlude := range map[string]string{"when is false": "yes", "when is refused": ""} {
		t.Run(name, func(t *testing.T) {
			c := apiClient(t)
			ns := newTestNamespace(t, c, "rewarn")
			setCIDRs(t, c, ns, "office", "10.0.0.0/8")
			newIngress(t, c, ns, "web", ns, map[string]string{groupAnnotation: "office", whitelistAnnotation: "1.1.1.1/32"})
			startController(t, generic.Options{})
			patch := loadSample(t, "ingress-whitelist.yaml", ns)
			// Absent label: the index fails, the target is refused; "yes": left alone; "no": acted on.
			patch.Spec.When = `.self.metadata.labels["pause"] != "yes"`
			create(t, c, patch)
			label := func(value string) {
				ing := getIngress(t, c, ns, "web")
				if value == "" {
					delete(ing.Labels, "pause")
				} else {
					ing.Labels["pause"] = value
				}
				require.NoError(t, c.Update(context.Background(), ing))
			}
			conflicts := func() int { return occurrences(eventsOf(t, c, ns, "web", generic.ReasonPatchConflict)) }
			label("no")
			eventually(t, "the first conflict Event", func() error {
				if conflicts() != 1 {
					return &mismatch{got: fmt.Sprint(conflicts()), want: "1"}
				}
				return nil
			})

			label(interlude)
			awaitStable(t, c, patch.Name)
			label("no")

			eventually(t, "the conflict recorded again", func() error {
				if conflicts() < 2 {
					return &mismatch{got: fmt.Sprint(conflicts()), want: "2"}
				}
				return nil
			})
		})
	}
}
