package generic_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/controllers/writers"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

// A target whose name is over 63 characters has a label that is cut and hashed: the sweep at start
// must not take the label for its name, find no target and delete the objects of a live one, also
// when the status that names the target was lost.
func TestLongTargetNameSurvivesARestartWithoutStatus(t *testing.T) {
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, "long")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	class := newGatewayClass(t, c, "long-class", istioClass)
	name := strings.Repeat("g", 70)
	newGateway(t, c, ns, name, ns, class, map[string]string{groupAnnotation: "office"})
	run := startController(t, generic.Options{})
	g := loadGenerate(t, "istio-l4-policy.yaml", ns)
	create(t, c, g)
	awaitPolicy(t, c, ns, name)
	// The cleanup of what the create left follows the apply: the controller owns what it created
	// through its apply only, so that a field it drops later goes.
	eventually(t, "only the apply owns the fields", func() error {
		for _, f := range awaitPolicy(t, c, ns, name).GetManagedFields() {
			if f.Operation != metav1.ManagedFieldsOperationApply {
				return &mismatch{got: string(f.Operation) + " of " + f.Manager, want: "Apply"}
			}
		}
		return nil
	})
	run.stop(t)
	fresh := &ipamv1alpha1.ClusterAllowListGenerate{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(g), fresh))
	fresh.Status = ipamv1alpha1.AllowListGenerateStatus{}
	require.NoError(t, c.Status().Update(context.Background(), fresh))

	startController(t, generic.Options{})

	st := awaitGenerateStatus(t, c, g.Name, "the policy is taken up again", func(s ipamv1alpha1.AllowListGenerateStatus) bool { return len(s.Generated) == 1 })
	assert.Equal(t, "Gateway/"+ns+"/"+name, st.Generated[0].Source, "the target, not its label")
	assert.NotNil(t, policy(t, c, ns, name), "the policy of a live target is not deleted")
}

// A configuration error is reported for the targets the object selects, not for every object of
// the kind.
func TestConfigurationErrorIsReportedForSelectedTargetsOnly(t *testing.T) {
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, "setup")
	other := newTestNamespace(t, c, "setup-other")
	newGateway(t, c, ns, "mine", ns, "x", nil)
	newGateway(t, c, other, "not-mine", other, "x", nil)
	startController(t, generic.Options{})
	g := loadGenerate(t, "istio-l4-policy.yaml", ns)
	g.Spec.Template.Raw = []byte(`{"apiVersion":"\"security.istio.io/v1\""}`) // no kind

	create(t, c, g)

	st := awaitGenerateStatus(t, c, g.Name, "Invalid", func(s ipamv1alpha1.AllowListGenerateStatus) bool {
		return hasCondition(s.Conditions, ipamv1alpha1.ConditionInvalid, metav1.ConditionTrue)
	})
	msg := conditionMessage(st.Conditions, ipamv1alpha1.ConditionInvalid)
	assert.Contains(t, msg, ns+"/mine")
	assert.NotContains(t, msg, "not-mine")
	assert.NotContains(t, msg, "(and ", "one target is selected")
}

// A namespaced AllowListGenerate writes in its own namespace: a spec.namespace is refused, not
// ignored, and nothing is written.
func TestNamespacedGenerateRefusesANamespace(t *testing.T) {
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, "nsfield")
	elsewhere := newTestNamespace(t, c, "nsfield-other")
	newGateway(t, c, ns, "edge", ns, "x", nil)
	startController(t, generic.Options{})
	g := &ipamv1alpha1.AllowListGenerate{ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: ns}}
	g.Spec.TargetRef = ipamv1alpha1.TargetRef{APIVersion: "gateway.networking.k8s.io/v1", Kind: "Gateway", Selector: &metav1.LabelSelector{MatchLabels: scopeLabels(ns)}}
	g.Spec.Namespace = elsewhere
	g.Spec.Name = ".self.metadata.name"
	g.Spec.Template.Raw = []byte(`{"apiVersion":"\"v1\"","kind":"\"ConfigMap\""}`)

	create(t, c, g)

	eventually(t, "the Invalid condition", func() error {
		got := &ipamv1alpha1.AllowListGenerate{}
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(g), got))
		if !hasCondition(got.Status.Conditions, ipamv1alpha1.ConditionInvalid, metav1.ConditionTrue) {
			return &mismatch{got: "no Invalid", want: "Invalid"}
		}
		assert.Contains(t, conditionMessage(got.Status.Conditions, ipamv1alpha1.ConditionInvalid), "spec.namespace")
		return nil
	})
	for _, where := range []string{ns, elsewhere} {
		err := c.Get(context.Background(), client.ObjectKey{Namespace: where, Name: "edge"}, getConfigMapObject())
		assert.True(t, apierrors.IsNotFound(err), "nothing is written in %s", where)
	}
}

// What lookup() reads is not watched, so a target that read something is reconciled again after the
// TTL of the namespace cache: a namespace label that is removed stops admitting the route.
func TestRemovedNamespaceLabelStopsAdmittingTheRoute(t *testing.T) {
	selector := map[string]any{"namespaces": map[string]any{"from": "Selector", "selector": map[string]any{"matchLabels": map[string]any{"team": "a"}}}}
	s := startL7(t, "ttl", listener("http", "", selector))
	routeNS := newTestNamespace(t, s.c, "ttl-routes")
	setLabels := func(l map[string]string) {
		require.NoError(t, s.c.Update(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: routeNS, Labels: l}}))
	}
	setLabels(map[string]string{"team": "a"})
	s.route(t, routeNS, "web", nil, appHost)
	s.run = startController(t, generic.Options{LookupTTL: 300 * time.Millisecond})
	s.generate = loadGenerate(t, "istio-l7-policy.yaml", s.scope)
	create(t, s.c, s.generate)
	awaitPolicies(t, s.c, s.gwNS, writers.CrossNamespacePolicyName(annotationPrefix, routeNS, "edge", "web", nil))

	setLabels(nil)

	awaitPolicies(t, s.c, s.gwNS)
}
