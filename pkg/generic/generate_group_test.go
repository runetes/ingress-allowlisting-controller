package generic_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

// The groupBy engine, on Gateways grouped by an annotation and a ConfigMap that lists the members of
// each group: what the engine does for any kind, apart from the Istio sample.

const (
	groupByAnnotation = `.self.metadata.?annotations.orValue({})[?"team"].orValue("")`
	// A group is called after its key; a target in no group is called after itself.
	groupName = `.groupKey == "" ? "alone-" + .group[0].metadata.name : "group-" + .groupKey`
	// groupData lists the members and the key, which is what the tests read.
	groupTemplate = `{"apiVersion":"\"v1\"","kind":"\"ConfigMap\"","data":{"members":"join(.group.map(m, m.metadata.namespace + \"/\" + m.metadata.name), \",\")","key":".groupKey"}}`
)

func teamGateway(t *testing.T, c client.Client, ns, name, scope, team string) *unstructured.Unstructured {
	t.Helper()
	var annotations map[string]string
	if team != "" {
		annotations = map[string]string{"team": team}
	}
	return newGateway(t, c, ns, name, scope, "x", annotations)
}

func groupTargeting(scope string) ipamv1alpha1.AllowListTargeting {
	return ipamv1alpha1.AllowListTargeting{TargetRef: ipamv1alpha1.TargetRef{
		APIVersion: "gateway.networking.k8s.io/v1", Kind: "Gateway", Selector: &metav1.LabelSelector{MatchLabels: scopeLabels(scope)},
	}}
}

func namespacedGroups(t *testing.T, c client.Client, ns, scope string) *ipamv1alpha1.AllowListGenerate {
	t.Helper()
	g := &ipamv1alpha1.AllowListGenerate{ObjectMeta: metav1.ObjectMeta{Name: "teams", Namespace: ns}}
	g.Spec.AllowListTargeting = groupTargeting(scope)
	g.Spec.GroupBy, g.Spec.Name = groupByAnnotation, groupName
	g.Spec.Template.Raw = []byte(groupTemplate)
	create(t, c, g)
	return g
}

func clusterGroups(t *testing.T, c client.Client, ns, scope string) *ipamv1alpha1.ClusterAllowListGenerate {
	t.Helper()
	g := &ipamv1alpha1.ClusterAllowListGenerate{ObjectMeta: metav1.ObjectMeta{Name: scope + "-teams"}}
	g.Spec.AllowListTargeting = groupTargeting(scope)
	g.Spec.GroupBy, g.Spec.Name = groupByAnnotation, `"cluster-" + (`+groupName+`)`
	g.Spec.Namespace = `"` + ns + `"`
	g.Spec.Template.Raw = []byte(groupTemplate)
	create(t, c, g)
	return g
}

func awaitGroupMap(t *testing.T, c client.Client, ns, name, members string) {
	t.Helper()
	eventually(t, "ConfigMap "+ns+"/"+name+" lists "+members, func() error {
		cm := getConfigMapObject()
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, cm); err != nil {
			return &mismatch{got: err.Error(), want: members}
		}
		if cm.Data["members"] != members {
			return &mismatch{got: cm.Data["members"], want: members}
		}
		return nil
	})
}

func awaitNoConfigMap(t *testing.T, c client.Client, ns, name string) {
	t.Helper()
	eventually(t, "ConfigMap "+ns+"/"+name+" is gone", func() error {
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, getConfigMapObject()); !apierrors.IsNotFound(err) {
			return &mismatch{got: "still there", want: "gone"}
		}
		return nil
	})
}

// A namespaced AllowListGenerate groups the targets of its own namespace only, whatever the other
// namespaces hold: a group never merges what the object cannot write to. A ClusterAllowListGenerate,
// which can write anywhere, groups every namespace.
func TestGroupBySecurityScope(t *testing.T) {
	installKinds(t)
	c := apiClient(t)
	ns, other := newTestNamespace(t, c, "gb1"), newTestNamespace(t, c, "gb1-other")
	teamGateway(t, c, ns, "a", ns, "red")
	teamGateway(t, c, ns, "b", ns, "red")
	teamGateway(t, c, other, "c", ns, "red")
	startController(t, generic.Options{})
	namespacedGroups(t, c, ns, ns)

	awaitGroupMap(t, c, ns, "group-red", ns+"/a,"+ns+"/b")
	assert.Empty(t, allConfigMapsOf(t, c, other), "nothing is written in the namespace of the target it must not group")

	// The Cluster kind of the same shape groups all three, in the namespace it names.
	clusterGroups(t, c, ns, ns)
	awaitGroupMap(t, c, ns, "cluster-group-red", ns+"/a,"+ns+"/b,"+other+"/c")
	assert.Empty(t, allConfigMapsOf(t, c, other))
}

// A target with no group key is generated alone, as a group of itself with an empty key, and the
// entry of the status names it as it does without groupBy.
func TestGroupByAloneTargetIsAGroupOfItself(t *testing.T) {
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, "gb2")
	teamGateway(t, c, ns, "solo", ns, "")
	startController(t, generic.Options{})
	g := namespacedGroups(t, c, ns, ns)

	awaitGroupMap(t, c, ns, "alone-solo", ns+"/solo")

	st := awaitNamespacedStatus(t, c, g, "one object", func(st ipamv1alpha1.AllowListGenerateStatus) bool { return len(st.Generated) == 1 })
	assert.Equal(t, "Gateway/"+ns+"/solo", st.Generated[0].Source)
	assert.Empty(t, st.Generated[0].Group, "alone: no group")
	cm := getConfigMap(t, c, ns, "alone-solo")
	assert.Empty(t, cm.Data["key"])
}

// A groupBy that gives no usable key (a value that is not a key, an empty key in a list, an error)
// does not reject the target: it is generated alone, or in the groups of its usable keys, with one
// InvalidMergeKey Warning Event, not one per reconcile.
func TestGroupByUnusableKeyIsGeneratedAloneWithAnEvent(t *testing.T) {
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, "gb6")
	num := teamGateway(t, c, ns, "num", ns, "")
	teamGateway(t, c, ns, "blank", ns, "")
	teamGateway(t, c, ns, "err", ns, "")
	run := startController(t, generic.Options{})
	g := &ipamv1alpha1.AllowListGenerate{ObjectMeta: metav1.ObjectMeta{Name: "teams", Namespace: ns}}
	g.Spec.AllowListTargeting = groupTargeting(ns)
	g.Spec.GroupBy = `.self.metadata.name == "num" ? [1] : (.self.metadata.name == "blank" ? ["red", ""] : .self.nope.x)`
	g.Spec.Name = groupName
	g.Spec.Template.Raw = []byte(groupTemplate)
	create(t, c, g)

	awaitGroupMap(t, c, ns, "alone-num", ns+"/num")
	awaitGroupMap(t, c, ns, "alone-err", ns+"/err")
	awaitGroupMap(t, c, ns, "group-red", ns+"/blank")

	for _, name := range []string{"num", "blank", "err"} {
		eventually(t, "one InvalidMergeKey Event for "+name, func() error {
			if n := len(eventsOf(t, c, ns, name, generic.ReasonInvalidGroupKey)); n != 1 {
				return &mismatch{got: string(rune('0' + n)), want: "1"}
			}
			return nil
		})
	}
	st := awaitNamespacedStatus(t, c, g, "three objects", func(st ipamv1alpha1.AllowListGenerateStatus) bool { return len(st.Generated) == 3 })
	assert.False(t, hasCondition(st.Conditions, ipamv1alpha1.ConditionInvalid, metav1.ConditionTrue), "the targets are not rejected")

	// Another reconcile of the same targets, with the same problem, says nothing more.
	mark := run.reqs.mark()
	updateObject(t, c, num, func(u *unstructured.Unstructured) { u.SetAnnotations(map[string]string{"touched": "1"}) })
	awaitRead(t, run.reqs, mark, "/apis/gateway.networking.k8s.io/v1/namespaces/"+ns+"/gateways/num")
	assert.Len(t, eventsOf(t, c, ns, "num", generic.ReasonInvalidGroupKey), 1)
}

// An empty key, like any unusable one, is the InvalidMergeKey Event and the target alone.
func TestGroupByEmptyKeyWarnsAndIsGeneratedAlone(t *testing.T) {
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, "gb7")
	teamGateway(t, c, ns, "solo", ns, "")
	startController(t, generic.Options{})
	namespacedGroups(t, c, ns, ns)

	awaitGroupMap(t, c, ns, "alone-solo", ns+"/solo")

	eventually(t, "the InvalidMergeKey Event", func() error {
		if n := len(eventsOf(t, c, ns, "solo", generic.ReasonInvalidGroupKey)); n != 1 {
			return &mismatch{got: string(rune('0' + n)), want: "1"}
		}
		return nil
	})
}

// A group that renders under a new name is deleted under the old one only when every group of the
// reconcile was written: where one is refused, the target keeps the objects it had.
func TestGroupByRenamedObjectsStayWhileAnotherGroupIsRefused(t *testing.T) {
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, "gb8")
	gw := newGateway(t, c, ns, "a", ns, "x", map[string]string{"v": "1"})
	startController(t, generic.Options{})
	g := &ipamv1alpha1.AllowListGenerate{ObjectMeta: metav1.ObjectMeta{Name: "teams", Namespace: ns}}
	g.Spec.AllowListTargeting = groupTargeting(ns)
	g.Spec.GroupBy = `['red', 'blue']`
	g.Spec.Name = `"g-" + .groupKey + "-" + .group[0].metadata.annotations.v`
	g.Spec.Template.Raw = []byte(groupTemplate)
	create(t, c, g)
	awaitGroupMap(t, c, ns, "g-red-1", ns+"/a")
	awaitGroupMap(t, c, ns, "g-blue-1", ns+"/a")
	foreign := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "g-blue-2"}, Data: map[string]string{"mine": "yes"}}
	create(t, c, foreign)

	updateObject(t, c, gw, func(u *unstructured.Unstructured) { u.SetAnnotations(map[string]string{"v": "2"}) })

	awaitGroupMap(t, c, ns, "g-red-2", ns+"/a")
	eventually(t, "the refusal", func() error {
		if len(eventsOf(t, c, ns, "a", generic.ReasonPolicyConflict)) == 0 {
			return &mismatch{got: "none", want: "an Event"}
		}
		return nil
	})
	awaitGroupMap(t, c, ns, "g-red-1", ns+"/a") // still there: g-blue-2 is not written
	awaitGroupMap(t, c, ns, "g-blue-1", ns+"/a")

	require.NoError(t, c.Delete(context.Background(), foreign))
	awaitGroupMap(t, c, ns, "g-blue-2", ns+"/a")
	awaitNoConfigMap(t, c, ns, "g-red-1")
	awaitNoConfigMap(t, c, ns, "g-blue-1")
}

// A target that leaves its group to be generated alone leaves it once its own object is written: where
// that object is refused, the group is all it has.
func TestGroupByTargetStaysInItsGroupWhileItsOwnObjectIsRefused(t *testing.T) {
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, "gb9")
	a := teamGateway(t, c, ns, "a", ns, "red")
	teamGateway(t, c, ns, "b", ns, "red")
	startController(t, generic.Options{})
	namespacedGroups(t, c, ns, ns)
	awaitGroupMap(t, c, ns, "group-red", ns+"/a,"+ns+"/b")
	foreign := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "alone-a"}, Data: map[string]string{"mine": "yes"}}
	create(t, c, foreign)

	updateObject(t, c, a, func(u *unstructured.Unstructured) { u.SetAnnotations(nil) })

	eventually(t, "the refusal", func() error {
		if len(eventsOf(t, c, ns, "a", generic.ReasonPolicyConflict)) == 0 {
			return &mismatch{got: "none", want: "an Event"}
		}
		return nil
	})
	time.Sleep(500 * time.Millisecond)
	awaitGroupMap(t, c, ns, "group-red", ns+"/a,"+ns+"/b") // a is still in it

	require.NoError(t, c.Delete(context.Background(), foreign))
	awaitGroupMap(t, c, ns, "alone-a", ns+"/a")
	awaitGroupMap(t, c, ns, "group-red", ns+"/b")
}

// A target that changes group is taken out of the one it left, which is generated again without it,
// and a group with nobody left has no object.
func TestGroupByMemberChangesGroup(t *testing.T) {
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, "gb3")
	a := teamGateway(t, c, ns, "a", ns, "red")
	b := teamGateway(t, c, ns, "b", ns, "red")
	startController(t, generic.Options{})
	g := namespacedGroups(t, c, ns, ns)
	awaitGroupMap(t, c, ns, "group-red", ns+"/a,"+ns+"/b")
	team := func(o *unstructured.Unstructured, v string) func() {
		return func() {
			updateObject(t, c, o, func(u *unstructured.Unstructured) { u.SetAnnotations(map[string]string{"team": v}) })
		}
	}

	team(a, "blue")()
	awaitGroupMap(t, c, ns, "group-blue", ns+"/a")
	awaitGroupMap(t, c, ns, "group-red", ns+"/b")
	st := awaitNamespacedStatus(t, c, g, "two groups", func(st ipamv1alpha1.AllowListGenerateStatus) bool { return len(st.Generated) == 2 })
	assert.Equal(t, []string{"blue", "red"}, groupsOf(st))

	team(b, "blue")()
	awaitGroupMap(t, c, ns, "group-blue", ns+"/a,"+ns+"/b")
	awaitNoConfigMap(t, c, ns, "group-red")
	st = awaitNamespacedStatus(t, c, g, "one group", func(st ipamv1alpha1.AllowListGenerateStatus) bool { return len(st.Generated) == 1 })
	assert.Equal(t, []string{"blue"}, groupsOf(st))
	assert.Empty(t, st.Generated[0].Source, "the object of a group has no source target")

	// A target that is deleted leaves its group, and the last one leaving deletes the object.
	require.NoError(t, c.Delete(context.Background(), a))
	awaitGroupMap(t, c, ns, "group-blue", ns+"/b")
	require.NoError(t, c.Delete(context.Background(), b))
	awaitNoConfigMap(t, c, ns, "group-blue")
	awaitNamespacedStatus(t, c, g, "nothing generated", func(st ipamv1alpha1.AllowListGenerateStatus) bool { return len(st.Generated) == 0 })
}

// What was generated for a group the members of which went while the controller was down is deleted
// at the next start: no reconcile of a member would find it.
func TestGroupByRestartDeletesGroupsWithoutMembers(t *testing.T) {
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, "gb4")
	a := teamGateway(t, c, ns, "a", ns, "red")
	teamGateway(t, c, ns, "b", ns, "blue")
	run := startController(t, generic.Options{})
	g := namespacedGroups(t, c, ns, ns)
	awaitGroupMap(t, c, ns, "group-red", ns+"/a")
	awaitGroupMap(t, c, ns, "group-blue", ns+"/b")
	awaitNamespacedStatus(t, c, g, "both recorded", func(st ipamv1alpha1.AllowListGenerateStatus) bool { return len(st.Generated) == 2 })
	run.stop(t)

	require.NoError(t, c.Delete(context.Background(), a))
	startController(t, generic.Options{})

	awaitNoConfigMap(t, c, ns, "group-red")
	awaitGroupMap(t, c, ns, "group-blue", ns+"/b")
	awaitNamespacedStatus(t, c, g, "only blue is recorded", func(st ipamv1alpha1.AllowListGenerateStatus) bool {
		return len(st.Generated) == 1 && groupsOf(st)[0] == "blue"
	})
}

// A group whose groupBy is removed from the spec has no group any more: the controller built from the
// new spec deletes the objects of the groups, and generates each target alone.
func TestGroupByRemovedFromTheSpecDeletesTheGroups(t *testing.T) {
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, "gb5")
	teamGateway(t, c, ns, "a", ns, "red")
	startController(t, generic.Options{})
	g := namespacedGroups(t, c, ns, ns)
	awaitGroupMap(t, c, ns, "group-red", ns+"/a")
	// The controller built from the new spec deletes the groups its predecessor recorded in the
	// status: the status is written after the object, so wait for it, and edit from a fresh read, as
	// that write is the controller's own and races the test's.
	awaitNamespacedStatus(t, c, g, "the group is recorded", func(st ipamv1alpha1.AllowListGenerateStatus) bool { return len(st.Generated) == 1 })

	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		got := &ipamv1alpha1.AllowListGenerate{}
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(g), got); err != nil {
			return err
		}
		got.Spec.GroupBy = ""
		got.Spec.Name = `.self.metadata.name`
		got.Spec.Template.Raw = []byte(`{"apiVersion":"\"v1\"","kind":"\"ConfigMap\"","data":{"members":".self.metadata.name"}}`)
		return c.Update(context.Background(), got)
	}))

	awaitNoConfigMap(t, c, ns, "group-red")
	awaitGroupMap(t, c, ns, "a", "a")
}

func groupsOf(st ipamv1alpha1.AllowListGenerateStatus) []string {
	var out []string
	for _, g := range st.Generated {
		out = append(out, g.Group)
	}
	return out
}

func allConfigMapsOf(t *testing.T, c client.Client, ns string) []configMap {
	t.Helper()
	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion("v1")
	list.SetKind("ConfigMapList")
	require.NoError(t, c.List(context.Background(), list, client.InNamespace(ns), client.MatchingLabels{"app.kubernetes.io/managed-by": managedBy}))
	out := make([]configMap, 0, len(list.Items))
	for _, it := range list.Items {
		data, _, _ := unstructured.NestedStringMap(it.Object, "data")
		out = append(out, configMap{Name: it.GetName(), Labels: it.GetLabels(), Data: data})
	}
	return out
}

type configMap struct {
	Name   string
	Labels map[string]string
	Data   map[string]string
}
