package generic_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

// ownerLabelsOf are the labels of the objects a generate object puts on what it creates for the
// Gateway ns/edge, without the generator label (what a legacy writer sets).
func ownerLabelsOf(ns string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/managed-by":                managedBy,
		generic.OwnerKindLabel(annotationPrefix):      "Gateway",
		generic.OwnerNamespaceLabel(annotationPrefix): ns,
		generic.OwnerNameLabel(annotationPrefix):      "edge",
	}
}

// An object a hard-coded writer created (the ownership labels, no generator label) is in the way
// like any other: the labels can be written by anyone, so they do not make it ours. It is refused,
// left as it is, and never deleted.
func TestLegacyWriterObjectIsAConflictNotAdopted(t *testing.T) {
	c := apiClient(t)
	installKinds(t)
	ns := newTestNamespace(t, c, "legacy")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	class := newGatewayClass(t, c, "legacy-class", istioClass)
	gw := newGateway(t, c, ns, "edge", ns, class, map[string]string{groupAnnotation: "office"})
	create(t, c, object(policyGVK, ns, "edge", ownerLabelsOf(ns), nil, map[string]any{"action": "DENY"}))
	startController(t, generic.Options{})
	g := loadGenerate(t, "istio-l4-policy.yaml", ns)
	create(t, c, g)

	st := awaitGenerateStatus(t, c, g.Name, "the legacy object is in the way", func(s ipamv1alpha1.AllowListGenerateStatus) bool {
		return len(s.Generated) == 1 && s.Generated[0].State == ipamv1alpha1.TrackedObjectConflict
	})

	assert.True(t, hasCondition(st.Conditions, ipamv1alpha1.ConditionConflict, metav1.ConditionTrue))
	assert.Equal(t, "DENY", nested(t, policy(t, c, ns, "edge"), "spec", "action"), "not overwritten")
	assert.Len(t, eventsOf(t, c, ns, "edge", "AllowlistPolicyConflict"), 1)

	// Neither the annotation going away nor the generate object going deletes it.
	updateObject(t, c, gw, func(o *unstructured.Unstructured) { o.SetAnnotations(nil) })
	awaitGenerateStatus(t, c, g.Name, "the target is released", func(s ipamv1alpha1.AllowListGenerateStatus) bool { return len(s.Generated) == 0 })
	require.NoError(t, c.Delete(context.Background(), g))
	time.Sleep(time.Second)
	assert.NotNil(t, policy(t, c, ns, "edge"), "never deleted")
}

// An object with our labels and the generator label of another generate object is in the way too.
func TestObjectOfAnotherGeneratorIsAConflict(t *testing.T) {
	c := apiClient(t)
	installKinds(t)
	ns := newTestNamespace(t, c, "othergen")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	class := newGatewayClass(t, c, "othergen-class", istioClass)
	newGateway(t, c, ns, "edge", ns, class, map[string]string{groupAnnotation: "office"})
	labels := ownerLabelsOf(ns)
	labels[generic.GeneratorLabel(annotationPrefix)] = "c-somebody-else"
	create(t, c, object(policyGVK, ns, "edge", labels, nil, map[string]any{"action": "DENY"}))
	startController(t, generic.Options{})
	g := loadGenerate(t, "istio-l4-policy.yaml", ns)
	create(t, c, g)

	awaitGenerateStatus(t, c, g.Name, "in the way", func(s ipamv1alpha1.AllowListGenerateStatus) bool {
		return len(s.Generated) == 1 && s.Generated[0].State == ipamv1alpha1.TrackedObjectConflict
	})
	assert.Equal(t, "DENY", nested(t, policy(t, c, ns, "edge"), "spec", "action"))
}

// The orphan sweep deletes what it generated for a target that is gone, and only that: the same
// labels with another owner kind are not its objects.
func TestStartupSweepChecksTheOwnerLabels(t *testing.T) {
	c := apiClient(t)
	installKinds(t)
	ns := newTestNamespace(t, c, "sweep")
	class := newGatewayClass(t, c, "sweep-class", istioClass)
	newGateway(t, c, ns, "other", ns, class, nil) // so that the controller has a target to look at
	g := loadGenerate(t, "istio-l4-policy.yaml", ns)
	labelsOf := func(kind string) map[string]string {
		l := ownerLabelsOf(ns)
		l[generic.GeneratorLabel(annotationPrefix)] = "c-" + g.Name
		l[generic.OwnerKindLabel(annotationPrefix)] = kind
		l[generic.OwnerNameLabel(annotationPrefix)] = "ghost"
		return l
	}
	create(t, c, object(policyGVK, ns, "orphan", labelsOf("Gateway"), nil, map[string]any{"action": "ALLOW"}))
	create(t, c, object(policyGVK, ns, "wrong-kind", labelsOf("Service"), nil, map[string]any{"action": "ALLOW"}))

	startController(t, generic.Options{})
	create(t, c, g)

	awaitNoPolicy(t, c, ns, "orphan")
	assert.NotNil(t, policy(t, c, ns, "wrong-kind"), "the owner kind is not the kind targeted: not ours to delete")
}

// lookup() runs with the controller's credentials on what users write: Secrets are never read, and a
// namespaced object reads its own namespace only.
func TestLookupIsRestricted(t *testing.T) {
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, "lk")
	elsewhere := newTestNamespace(t, c, "lk-other")
	create(t, c, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: elsewhere, Name: "flags"}, Data: map[string]string{"flag": "on"}})
	create(t, c, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "token"}, StringData: map[string]string{"k": "v"}})
	newGateway(t, c, ns, "edge", ns, "x", nil)
	startController(t, generic.Options{})
	probe := func(name, expr string) *ipamv1alpha1.AllowListGenerate {
		g := &ipamv1alpha1.AllowListGenerate{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
		g.Spec.TargetRef = ipamv1alpha1.TargetRef{APIVersion: "gateway.networking.k8s.io/v1", Kind: "Gateway", Selector: &metav1.LabelSelector{MatchLabels: scopeLabels(ns)}}
		g.Spec.When = expr
		g.Spec.Name = ".self.metadata.name + \"-\" + \"" + name + "\""
		g.Spec.Template.Raw = []byte(`{"apiVersion":"\"v1\"","kind":"\"ConfigMap\""}`)
		create(t, c, g)
		return g
	}
	invalid := func(g *ipamv1alpha1.AllowListGenerate) string {
		var msg string
		eventually(t, "the Invalid condition of "+g.Name, func() error {
			got := &ipamv1alpha1.AllowListGenerate{}
			require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(g), got))
			if !hasCondition(got.Status.Conditions, ipamv1alpha1.ConditionInvalid, metav1.ConditionTrue) {
				return &mismatch{got: "no Invalid", want: "Invalid"}
			}
			msg = conditionMessage(got.Status.Conditions, ipamv1alpha1.ConditionInvalid)
			return nil
		})
		return msg
	}

	secret := probe("secret", `has(lookup("v1", "Secret", "`+ns+`", "token").data)`)
	other := probe("other", `lookup("v1", "ConfigMap", "`+elsewhere+`", "flags").?data.flag.orValue("") == "on"`)

	assert.Contains(t, invalid(secret), "hold credentials")
	assert.Contains(t, invalid(other), "its own namespace")

	// The cluster kind may read another namespace (not Secrets).
	cluster := &ipamv1alpha1.ClusterAllowListGenerate{ObjectMeta: metav1.ObjectMeta{Name: "lk-cluster-" + ns}}
	cluster.Spec.TargetRef = ipamv1alpha1.TargetRef{APIVersion: "gateway.networking.k8s.io/v1", Kind: "Gateway", Selector: &metav1.LabelSelector{MatchLabels: scopeLabels(ns)}}
	cluster.Spec.When = `lookup("v1", "ConfigMap", "` + elsewhere + `", "flags").?data.flag.orValue("") == "on"`
	cluster.Spec.Name = ".self.metadata.name + \"-cluster\""
	cluster.Spec.Template.Raw = []byte(`{"apiVersion":"\"v1\"","kind":"\"ConfigMap\""}`)
	create(t, c, cluster)
	eventually(t, "the cluster kind reads another namespace", func() error {
		return c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "edge-cluster"}, getConfigMapObject())
	})
}

// A generate object whose kind is installed after it was created reports KindNotFound meanwhile, then
// generates and repairs drift: the watch of the generated kind is registered once the kind is served.
func TestKindInstalledAfterTheGenerateObject(t *testing.T) {
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, "late")
	newGateway(t, c, ns, "edge", ns, "x", nil)
	startController(t, generic.Options{KindNotFoundRetry: 200 * time.Millisecond})
	g := &ipamv1alpha1.AllowListGenerate{ObjectMeta: metav1.ObjectMeta{Name: "widgets", Namespace: ns}}
	g.Spec.TargetRef = ipamv1alpha1.TargetRef{APIVersion: "gateway.networking.k8s.io/v1", Kind: "Gateway", Selector: &metav1.LabelSelector{MatchLabels: scopeLabels(ns)}}
	g.Spec.Name = ".self.metadata.name"
	// A group of its own: the API server is shared, and a kind stays installed once created.
	group := ns + ".example.dev"
	g.Spec.Template.Raw = []byte(`{"apiVersion":"\"` + group + `/v1\"","kind":"\"Widget\"","spec":{"size":"1"}}`)
	create(t, c, g)

	eventually(t, "KindNotFound", func() error {
		got := &ipamv1alpha1.AllowListGenerate{}
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(g), got))
		if !hasCondition(got.Status.Conditions, ipamv1alpha1.ConditionKindNotFound, metav1.ConditionTrue) {
			return &mismatch{got: "no KindNotFound", want: "KindNotFound"}
		}
		return nil
	})

	createCRD(t, sharedAPI(t), group, "Widget", "widgets")
	widget := func() *unstructured.Unstructured {
		w := &unstructured.Unstructured{}
		w.SetAPIVersion(group + "/v1")
		w.SetKind("Widget")
		return w
	}
	eventually(t, "the Widget is generated", func() error {
		return c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "edge"}, widget())
	})
	awaitNamespacedStatus(t, c, g, "Widget recorded", func(s ipamv1alpha1.AllowListGenerateStatus) bool { return len(s.Generated) == 1 })

	// Drift is repaired: the generated kind is watched.
	w := widget()
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "edge"}, w))
	require.NoError(t, c.Delete(context.Background(), w))
	eventually(t, "the deleted Widget is generated again", func() error {
		got := widget()
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "edge"}, got); err != nil {
			return err
		}
		if got.GetUID() == w.GetUID() {
			return &mismatch{got: "the same object", want: "a new one"}
		}
		return nil
	})
}
