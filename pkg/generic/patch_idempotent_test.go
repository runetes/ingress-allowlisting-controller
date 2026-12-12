package generic_test

import (
	"context"
	"math/rand"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

// A reconcile whose rendered output equals what was last applied writes nothing: the order in
// which the CIDRs are listed must not reach the output, so that a source that returns its CIDRs
// in another order every time cannot make the controller write, and its write retrigger it, forever.

// idempotence is a patched Ingress and what a reshuffle of its CIDRs must leave alone.
type idempotence struct {
	c      client.Client
	ns     string
	patch  string
	run    *running
	hash   string
	events int
}

func startIdempotence(t *testing.T, prefix string, prepare func(c client.Client, ns string) map[string]string) *idempotence {
	t.Helper()
	c := apiClient(t)
	ns := newTestNamespace(t, c, prefix)
	annotations := prepare(c, ns)
	newIngress(t, c, ns, "web", ns, annotations)
	run := startController(t, generic.Options{})
	patch := loadSample(t, "ingress-whitelist.yaml", ns)
	create(t, c, patch)
	st := awaitStatus(t, c, patch.Name, "web is patched", func(s ipamv1alpha1.AllowListPatchStatus) bool {
		return len(s.Patched) == 1 && s.Patched[0].State == ipamv1alpha1.TrackedObjectApplied
	})
	awaitStable(t, c, patch.Name)
	return &idempotence{c: c, ns: ns, patch: patch.Name, run: run, hash: st.Patched[0].Hash, events: countEvents(t, c, ns)}
}

func countEvents(t *testing.T, c client.Client, ns string) int {
	t.Helper()
	return len(allEvents(t, c, ns))
}

// assertNothingWritten waits until the controller looked at the Ingress again, then checks that
// it wrote nothing, kept the hash, and recorded no Event.
func (i *idempotence) assertNothingWritten(t *testing.T, mark int, version string) {
	t.Helper()
	awaitRead(t, i.run.reqs, mark, ingressPath(i.ns, "web"))
	assert.Empty(t, i.run.reqs.writesSince(mark), "no API write")
	st := patchStatus(t, i.c, i.patch)
	assert.Equal(t, i.hash, st.Patched[0].Hash, "the same hash")
	assert.Equal(t, version, patchVersion(t, i.c, i.patch), "the status is not written")
	assert.Equal(t, i.events, countEvents(t, i.c, i.ns), "no new Event")
}

func reversed(l []string) []string {
	out := slices.Clone(l)
	slices.Reverse(out)
	return out
}

func shuffled(l []string) []string {
	out := slices.Clone(l)
	rand.Shuffle(len(out), func(a, b int) { out[a], out[b] = out[b], out[a] })
	return out
}

var someCIDRs = []string{"10.0.0.0/8", "192.168.0.0/16", "172.16.0.0/12", "23.0.0.0/12", "fd00::/8", "2001:db8::/32"}

func TestShuffledCIDRsOfACIDRsObjectWriteNothing(t *testing.T) {
	i := startIdempotence(t, "idem-cidrs", func(c client.Client, ns string) map[string]string {
		setCIDRs(t, c, ns, "office", someCIDRs...)
		return map[string]string{groupAnnotation: "office"}
	})
	for round := range 3 {
		mark, version := i.run.reqs.mark(), patchVersion(t, i.c, i.patch)
		order := shuffled(someCIDRs)
		if round == 0 {
			order = reversed(someCIDRs)
		}
		setCIDRs(t, i.c, i.ns, "office", order...)

		i.assertNothingWritten(t, mark, version)
	}
}

func TestShuffledCIDRsOfARemoteSourceWriteNothing(t *testing.T) {
	i := startIdempotence(t, "idem-remote", func(c client.Client, ns string) map[string]string {
		remote := &ipamv1alpha1.CIDRs{}
		remote.Namespace, remote.Name = ns, "feed"
		remote.Spec.Location.URI = "https://example.com/ranges.json"
		remote.Spec.Location.CEL = "data"
		create(t, c, remote)
		setCIDRs(t, c, ns, "feed", someCIDRs...)
		return map[string]string{groupAnnotation: "feed"}
	})
	// The CIDRs controller writes the status of a remote source in the order the feed answered.
	for range 3 {
		mark, version := i.run.reqs.mark(), patchVersion(t, i.c, i.patch)
		setCIDRs(t, i.c, i.ns, "feed", shuffled(someCIDRs)...)

		i.assertNothingWritten(t, mark, version)
	}
}

func TestShuffledCIDRsAcrossTwoCIDRsObjectsWriteNothing(t *testing.T) {
	first, second := someCIDRs[:3], someCIDRs[3:]
	i := startIdempotence(t, "idem-two", func(c client.Client, ns string) map[string]string {
		setCIDRs(t, c, ns, "a", first...)
		setCIDRs(t, c, ns, "b", second...)
		return map[string]string{groupAnnotation: "a,b"}
	})

	// The CIDRs move between the two objects, each listed in another order, and the union stays.
	steps := []struct {
		name  string
		cidrs []string
	}{
		{"a", shuffled(someCIDRs)},
		{"b", shuffled(first)},
		{"a", shuffled(second)},
		{"b", shuffled(someCIDRs)},
	}
	for _, step := range steps {
		mark, version := i.run.reqs.mark(), patchVersion(t, i.c, i.patch)
		setCIDRs(t, i.c, i.ns, step.name, step.cidrs...)
		i.assertNothingWritten(t, mark, version)
	}

	// The Ingress names them the other way round: a user's write, which the patch must not answer.
	mark, version := i.run.reqs.mark(), patchVersion(t, i.c, i.patch)
	ing := getIngress(t, i.c, i.ns, "web")
	ing.Annotations[groupAnnotation] = "b,a"
	require.NoError(t, i.c.Update(context.Background(), ing))
	i.assertNothingWritten(t, mark, version)
	assert.Equal(t, "10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,2001:db8::/32,23.0.0.0/12,fd00::/8", whitelistOf(t, i.c, i.ns, "web"))
}
