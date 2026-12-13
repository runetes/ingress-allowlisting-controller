package generic_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

// The scenarios of the controller around the writers rather than in them (P30-P33): which objects
// it watches, a kind that appears later, several instances side by side, and the permissions it
// needs.

// informerOf returns the informer of the resource the supervisor holds, or false.
func informerOf(sup *generic.Supervisor, resource string) (selector string, found bool) {
	for _, info := range sup.Informers() {
		if info.GVR.Resource == resource {
			return info.Selector, true
		}
	}
	return "", false
}

// TestParitySelectorRestrictsInformer is P30 (the legacy --httproute-label-selector): the label
// selector of the target is applied by the API server to the informer of the target kind, so the
// objects it does not select cost no traffic, and are not acted on.
func TestParitySelectorRestrictsInformer(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "p30")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	annotated := map[string]string{groupAnnotation: "office"}
	newIngress(t, c, ns, "inside", ns, annotated)
	newIngress(t, c, ns, "outside", "another-"+ns, annotated)
	run := startController(t, generic.Options{})
	mark := run.reqs.mark()

	create(t, c, loadSample(t, "ingress-whitelist.yaml", ns))

	awaitWhitelist(t, c, ns, "inside", "10.0.0.0/8")
	selector, found := informerOf(run.sup, "ingresses")
	require.True(t, found, "the Ingress informer exists")
	assert.Equal(t, "parity-test="+ns, selector, "the selector of targetRef is the one of the informer")

	// What the selector leaves out is never looked at, even when it changes.
	out := getIngress(t, c, ns, "outside")
	out.Labels["unrelated"] = "change"
	require.NoError(t, c.Update(context.Background(), out))
	time.Sleep(time.Second)
	assert.Zero(t, run.reqs.readsSince(mark, ingressPath(ns, "outside")), "an Ingress the selector leaves out is not reconciled")
	assert.Empty(t, whitelistOf(t, c, ns, "outside"))
}

// TestParityLateCRD is P31 (isCRDInstalled, which today runs once at start): an object whose kind
// is not served yet reports KindNotFound and starts, with the informer of the kind, once the CRD
// is installed, with no restart of the controller.
func TestParityLateCRD(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "p31")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	group := ns + ".example.dev"
	run := startController(t, generic.Options{KindNotFoundRetry: 200 * time.Millisecond})
	patch := loadSample(t, "ingress-whitelist.yaml", ns)
	patch.Spec.TargetRef.APIVersion = group + "/v1"
	patch.Spec.TargetRef.Kind = "Widget"
	create(t, c, patch)

	awaitStatus(t, c, patch.Name, "KindNotFound", func(s ipamv1alpha1.AllowListPatchStatus) bool {
		return hasCondition(s.Conditions, ipamv1alpha1.ConditionKindNotFound, metav1.ConditionTrue)
	})
	assert.Empty(t, run.sup.Running(), "no controller meanwhile")

	createCRD(t, sharedAPI(t), group, "Widget", "widgets")
	widget := &unstructured.Unstructured{}
	widget.SetAPIVersion(group + "/v1")
	widget.SetKind("Widget")
	widget.SetNamespace(ns)
	widget.SetName("late")
	widget.SetLabels(scopeLabels(ns))
	widget.SetAnnotations(map[string]string{groupAnnotation: "office"})
	create(t, c, widget)

	eventually(t, "the Widget is patched", func() error {
		got := &unstructured.Unstructured{}
		got.SetAPIVersion(group + "/v1")
		got.SetKind("Widget")
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(widget), got); err != nil {
			return err
		}
		if v := got.GetAnnotations()[whitelistAnnotation]; v != "10.0.0.0/8" {
			return &mismatch{got: v, want: "10.0.0.0/8"}
		}
		return nil
	})
	assert.Len(t, run.sup.Running(), 1, "the controller was built again once the kind was served")
	awaitStatus(t, c, patch.Name, "KindNotFound cleared", func(s ipamv1alpha1.AllowListPatchStatus) bool {
		return !hasCondition(s.Conditions, ipamv1alpha1.ConditionKindNotFound, metav1.ConditionTrue)
	})
	_, found := informerOf(run.sup, "widgets")
	assert.True(t, found, "the informer of the new kind runs")
}

// TestParityTwoPrefixes is P32 (writers/policy_names_test.go, --annotation-prefix and --as): two
// controllers of one cluster, each with its own annotation prefix and managed-by value, run the
// same sample side by side: each acts on the targets that name a group under its prefix, labels what
// it generates with its own prefix, managed-by and generator, and neither sweeps, rewrites or
// deletes the other's objects.
func TestParityTwoPrefixes(t *testing.T) {
	const alpha, beta = "alpha.example.dev", "beta.example.dev"
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, "p32")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	class := newGatewayClass(t, c, "p32-class", istioClass)
	newGateway(t, c, ns, "edge-alpha", ns, class, map[string]string{alpha + "/allowlist-group": "office"})
	newGateway(t, c, ns, "edge-beta", ns, class, map[string]string{beta + "/allowlist-group": "office"})
	gen := loadGenerate(t, "istio-l4-policy.yaml", ns)
	create(t, c, gen)

	startController(t, generic.Options{AnnotationPrefix: beta, NamePrefix: "beta"})
	fromBeta := awaitPolicy(t, c, ns, "edge-beta")
	assert.Equal(t, map[string]string{
		"app.kubernetes.io/managed-by":    "beta-" + managedBy,
		generic.OwnerKindLabel(beta):      "Gateway",
		generic.OwnerNamespaceLabel(beta): ns,
		generic.OwnerNameLabel(beta):      "edge-beta",
		generic.GeneratorLabel(beta):      "c-" + gen.Name,
	}, fromBeta.GetLabels())

	// The second instance starts: its startup sweep and its reconciles leave the first one's alone.
	startController(t, generic.Options{AnnotationPrefix: alpha, NamePrefix: "alpha"})
	fromAlpha := awaitPolicy(t, c, ns, "edge-alpha")
	assert.Equal(t, map[string]string{
		"app.kubernetes.io/managed-by":     "alpha-" + managedBy,
		generic.OwnerKindLabel(alpha):      "Gateway",
		generic.OwnerNamespaceLabel(alpha): ns,
		generic.OwnerNameLabel(alpha):      "edge-alpha",
		generic.GeneratorLabel(alpha):      "c-" + gen.Name,
	}, fromAlpha.GetLabels())
	awaitPolicies(t, c, ns, "edge-alpha", "edge-beta")
	kept := policy(t, c, ns, "edge-beta")
	require.NotNil(t, kept)
	assert.Equal(t, fromBeta.GetUID(), kept.GetUID(), "the first instance's policy was not replaced")

	// One instance's target loses its group: only that instance's policy goes.
	updateObject(t, c, object(gatewayGVK, ns, "edge-alpha", nil, nil, nil), func(g *unstructured.Unstructured) {
		g.SetAnnotations(map[string]string{"touched": "1"})
	})
	awaitPolicies(t, c, ns, "edge-beta")
	assert.Equal(t, fromBeta.GetUID(), policy(t, c, ns, "edge-beta").GetUID())
}

// rbacUser creates a ClusterRole holding rules, bound to a user of its own, and returns the
// configuration of that user and a function that replaces the rules.
func rbacUser(t *testing.T, c client.Client, rules []rbacv1.PolicyRule) (*rest.Config, func([]rbacv1.PolicyRule)) {
	t.Helper()
	cfg := sharedAPI(t)
	name := testID("rbac-user")
	user, err := sharedEnv.AddUser(envtest.User{Name: name}, cfg)
	require.NoError(t, err)
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: rules}
	create(t, c, role)
	create(t, c, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: name}},
	})
	return user.Config(), func(rules []rbacv1.PolicyRule) {
		got := &rbacv1.ClusterRole{}
		require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: name}, got))
		got.Rules = rules
		require.NoError(t, c.Update(context.Background(), got))
	}
}

// ownRules are the permissions every controller needs whatever the objects ask for: its own kinds,
// the CIDRs and the Events.
func ownRules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		{APIGroups: []string{"ipam.runetes.dev"}, Resources: []string{"*"}, Verbs: []string{"*"}},
		{APIGroups: []string{"events.k8s.io"}, Resources: []string{"events"}, Verbs: []string{"create", "patch", "update"}},
	}
}

func rule(group, resource string, verbs ...string) rbacv1.PolicyRule {
	return rbacv1.PolicyRule{APIGroups: []string{group}, Resources: []string{resource}, Verbs: verbs}
}

// rbacMissing returns the message of the RBACMissing condition, an error while there is none.
func rbacMissing(conds []metav1.Condition) (string, error) {
	for _, c := range conds {
		if c.Type == ipamv1alpha1.ConditionRBACMissing && c.Status == metav1.ConditionTrue {
			return c.Message, nil
		}
	}
	return "", &mismatch{got: "no RBACMissing", want: "RBACMissing"}
}

// TestParityRBACPreflight is P33 (rbac_test.go, checkRBAC): the permissions an object needs are
// asked of the API server with a SelfSubjectAccessReview for each kind and verb, before its
// controller starts. A missing one is the RBACMissing condition naming it, no controller and no
// write; the object starts by itself once the permission is granted.
func TestParityRBACPreflight(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "p33")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	newIngress(t, c, ns, "web", ns, map[string]string{groupAnnotation: "office"})
	rules := append(ownRules(), rule("networking.k8s.io", "ingresses", "get", "list", "watch"))
	cfg, setRules := rbacUser(t, c, rules)
	run := startControllerWith(t, cfg, generic.Options{RBACRetry: 200 * time.Millisecond})
	patch := loadSample(t, "ingress-whitelist.yaml", ns)

	create(t, c, patch)

	var message string
	eventually(t, "RBACMissing", func() (err error) {
		message, err = rbacMissing(patchStatus(t, c, patch.Name).Conditions)
		return err
	})
	assert.Contains(t, message, "patch ingresses.networking.k8s.io")
	assert.NotContains(t, message, "get ", "what is granted is not reported")
	assert.Empty(t, run.sup.Running(), "no controller without the permission")
	assert.Empty(t, whitelistOf(t, c, ns, "web"))

	setRules(append(rules, rule("networking.k8s.io", "ingresses", "patch")))

	awaitWhitelist(t, c, ns, "web", "10.0.0.0/8")
	awaitStatus(t, c, patch.Name, "RBACMissing cleared", func(s ipamv1alpha1.AllowListPatchStatus) bool {
		_, err := rbacMissing(s.Conditions)
		return err != nil
	})
}

// The CIDRs and ClusterCIDRs objects are watched by every controller: reading them is checked too,
// so a role without them is RBACMissing instead of a controller that waits on its informer.
func TestRBACPreflightChecksTheCIDRsKinds(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "p33c")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	newIngress(t, c, ns, "web", ns, map[string]string{groupAnnotation: "office"})
	kinds := []string{"allowlistpatches", "clusterallowlistpatches", "allowlistgenerates", "clusterallowlistgenerates"}
	rules := []rbacv1.PolicyRule{
		{APIGroups: []string{"ipam.runetes.dev"}, Resources: kinds, Verbs: []string{"get", "list", "watch"}},
		{APIGroups: []string{"ipam.runetes.dev"}, Resources: []string{"allowlistpatches/status", "clusterallowlistpatches/status"}, Verbs: []string{"patch", "update"}},
		{APIGroups: []string{"events.k8s.io"}, Resources: []string{"events"}, Verbs: []string{"create", "patch", "update"}},
		rule("networking.k8s.io", "ingresses", "get", "list", "watch", "patch"),
	}
	cfg, setRules := rbacUser(t, c, rules)
	run := startControllerWith(t, cfg, generic.Options{RBACRetry: 200 * time.Millisecond})
	patch := loadSample(t, "ingress-whitelist.yaml", ns)

	create(t, c, patch)

	var message string
	eventually(t, "RBACMissing", func() (err error) {
		message, err = rbacMissing(patchStatus(t, c, patch.Name).Conditions)
		return err
	})
	for _, resource := range []string{"cidrs.ipam.runetes.dev", "clustercidrs.ipam.runetes.dev"} {
		for _, verb := range []string{"get", "list", "watch"} {
			assert.Contains(t, message, verb+" "+resource)
		}
	}
	assert.Empty(t, run.sup.Running(), "no controller waiting on an informer it cannot fill")

	setRules(append(rules, rule("ipam.runetes.dev", "cidrs", "get", "list", "watch"), rule("ipam.runetes.dev", "clustercidrs", "get", "list", "watch")))

	awaitWhitelist(t, c, ns, "web", "10.0.0.0/8")
}

// A patch in mode Update writes with update, not patch: that is the verb asked for, and the one a
// role that only patches is missing.
func TestRBACPreflightAsksForUpdateInModeUpdate(t *testing.T) {
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, "p33u")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	newRoute(t, c, ns, "web", ns, map[string]string{groupAnnotation: "office"}, nil, []any{parentRef("", "gw")}, prefixRule("/a"))
	rules := append(ownRules(), rule(gatewayGroup, "httproutes", "get", "list", "watch", "patch"))
	cfg, setRules := rbacUser(t, c, rules)
	run := startControllerWith(t, cfg, generic.Options{RBACRetry: 200 * time.Millisecond})
	patch := loadNamespacedPatch(t, "traefik-extension-ref.yaml", ns)

	create(t, c, patch)

	var message string
	eventually(t, "RBACMissing", func() (err error) {
		got := &ipamv1alpha1.AllowListPatch{}
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(patch), got))
		message, err = rbacMissing(got.Status.Conditions)
		return err
	})
	assert.Contains(t, message, "update httproutes.gateway.networking.k8s.io")
	assert.NotContains(t, message, "patch httproutes", "patch is granted, and not what mode Update uses")
	assert.Empty(t, run.sup.Running())

	setRules(append(rules, rule(gatewayGroup, "httproutes", "update")))

	eventually(t, "the controller starts once update is granted", func() error {
		if len(run.sup.Running()) == 0 {
			return &mismatch{got: "no controller", want: "one"}
		}
		return nil
	})
}

// A generate object is checked on the kinds it generates as well as on its targets.
func TestRBACPreflightChecksTheGeneratedKind(t *testing.T) {
	installKinds(t)
	c := apiClient(t)
	ns := newTestNamespace(t, c, "p33g")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	class := newGatewayClass(t, c, "p33g-class", istioClass)
	newGateway(t, c, ns, "edge", ns, class, map[string]string{groupAnnotation: "office"})
	reads := []rbacv1.PolicyRule{
		rule(gatewayGroup, "gateways", "get", "list", "watch"),
		rule(gatewayGroup, "gatewayclasses", "get", "list", "watch"),
		rule(istioGroup, "authorizationpolicies", "get", "list", "watch"),
	}
	cfg, setRules := rbacUser(t, c, append(ownRules(), reads...))
	run := startControllerWith(t, cfg, generic.Options{RBACRetry: 200 * time.Millisecond})
	gen := loadGenerate(t, "istio-l4-policy.yaml", ns)

	create(t, c, gen)

	var message string
	eventually(t, "RBACMissing", func() (err error) {
		message, err = rbacMissing(generateStatus(t, c, gen.Name).Conditions)
		return err
	})
	for _, verb := range []string{"create", "delete", "patch"} {
		assert.Contains(t, message, verb+" authorizationpolicies.security.istio.io")
	}
	assert.NotContains(t, message, "gateways", "the targets are readable")
	assert.Empty(t, run.sup.Running())
	assert.Empty(t, policiesOf(t, c, ns))

	setRules(append(ownRules(), append(reads, rule(istioGroup, "authorizationpolicies", "create", "patch", "delete"))...))

	awaitPolicy(t, c, ns, "edge")
}

// A targetRef without a selector leaves every object of the kind a candidate, and `match` decides:
// the Ingress that names a group is patched, whatever its labels, and the one that does not is not.
func TestTargetRefWithoutSelectorIsDecidedByMatch(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "nosel")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	named := newIngress(t, c, ns, "named", "any-label", map[string]string{groupAnnotation: "office"})
	newIngress(t, c, ns, "plain", "any-label", nil)
	require.Equal(t, "any-label", named.Labels["parity-test"])
	startController(t, generic.Options{})
	sample := loadSample(t, "ingress-whitelist.yaml", ns)
	patch := &ipamv1alpha1.AllowListPatch{ObjectMeta: metav1.ObjectMeta{Name: sample.Name, Namespace: ns}, Spec: sample.Spec}
	patch.Spec.TargetRef.Selector = nil

	create(t, c, patch)

	awaitWhitelist(t, c, ns, "named", "10.0.0.0/8")
	assert.Empty(t, whitelistOf(t, c, ns, "plain"))
}
