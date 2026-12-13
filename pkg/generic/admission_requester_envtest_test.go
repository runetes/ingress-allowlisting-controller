package generic_test

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

var _ = generic.ValidatePath

// grantInNamespace lets user do what the rules say in ns, with a Role and a RoleBinding.
func grantInNamespace(t *testing.T, admin client.Client, ns, user, name string, rules ...rbacv1.PolicyRule) {
	t.Helper()
	require.NoError(t, admin.Create(context.Background(), &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Rules: rules}))
	require.NoError(t, admin.Create(context.Background(), &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: name},
		Subjects:   []rbacv1.Subject{{Kind: "User", APIGroup: "rbac.authorization.k8s.io", Name: user}},
	}))
}

// userClient is a client that acts as user, and the warnings it receives.
func userClient(t *testing.T, user string) (client.Client, *warnings) {
	t.Helper()
	cfg := rest.CopyConfig(admissionAPI(t))
	cfg.Impersonate = rest.ImpersonationConfig{UserName: user}
	w := &warnings{}
	cfg.WarningHandlerWithContext = w
	c, err := client.New(cfg, client.Options{Scheme: testScheme(t)})
	require.NoError(t, err)
	return c, w
}

// TestAdmissionWebhookDryRunsOnlyWhatTheRequesterMay verifies the dry-run, which runs with the
// controller's credentials, reads and applies only what the user who creates the object may read and
// write: a user who can create the object but not read the Ingresses learns nothing of them, nor of
// what lookup() reads, from the warnings.
func TestAdmissionWebhookDryRunsOnlyWhatTheRequesterMay(t *testing.T) {
	admin, _ := admissionClient(t)
	ns := newTestNamespace(t, admin, "adm")
	newIngress(t, admin, ns, "web", ns, nil)
	require.NoError(t, admin.Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "cm"}, Data: map[string]string{"v": "TOPSECRET-VALUE"},
	}))
	user := "limited-" + ns
	grantInNamespace(t, admin, ns, user, "creator", rbacv1.PolicyRule{
		APIGroups: []string{"ipam.runetes.dev"}, Resources: []string{"allowlistpatches"}, Verbs: []string{"create", "get", "delete"},
	})
	limited, seen := userClient(t, user)

	// The class comes from a ConfigMap, and is not a valid name: the API server's refusal quotes it.
	create := func(name string) []string {
		t.Helper()
		obj := decodeObject(t, `
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListPatch
metadata: {name: `+name+`, namespace: `+ns+`}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  patch:
    spec:
      ingressClassName: lookup("v1", "ConfigMap", "`+ns+`", "cm").data.v`)
		seen.take()
		require.NoError(t, limited.Create(context.Background(), obj))
		return seen.take()
	}
	assertNoData := func(t *testing.T, warnings []string) {
		t.Helper()
		all := strings.Join(warnings, "\n")
		assert.NotContains(t, all, "TOPSECRET-VALUE")
		assert.NotContains(t, all, "web.example.com", "nothing of the Ingress")
	}

	t.Run("a requester who may not read the Ingresses gets no dry-run and no data", func(t *testing.T) {
		got := create("no-access")

		assertNoData(t, got)
		assert.False(t, anyWarning(got, "dry-run apply to"), "%q", got)
		assert.True(t, anyWarning(got, "the requester may not get ingresses.networking.k8s.io"), "the missing permission is named: %q", got)
	})

	grantInNamespace(t, admin, ns, user, "ingresses", rbacv1.PolicyRule{
		APIGroups: []string{"networking.k8s.io"}, Resources: []string{"ingresses"}, Verbs: []string{"get", "list", "patch"},
	})

	t.Run("a requester who may not read what lookup() reads does not see it", func(t *testing.T) {
		var got []string
		eventually(t, "the grant takes effect", func() error {
			got = create(testID("no-lookup"))
			if anyWarning(got, "may not get ingresses") {
				return assert.AnError
			}
			return nil
		})

		assertNoData(t, got)
		assert.True(t, anyWarning(got, "the requester may not get configmaps"), "%q", got)
	})

	grantInNamespace(t, admin, ns, user, "configmaps", rbacv1.PolicyRule{
		APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get"},
	})

	t.Run("a requester who may read and patch gets the dry-run", func(t *testing.T) {
		eventually(t, "the grant takes effect", func() error {
			if got := create(testID("access")); !anyWarning(got, "dry-run apply to Ingress "+ns+"/web") {
				return assert.AnError
			}
			return nil
		})
	})
}

// TestAdmissionWebhookDryRunsAModeUpdatePatchOnlyWithUpdate verifies a patch in mode Update is dry-run
// with the update verb of the requester, not the patch one: the controller writes the target with
// an update, so that is what the requester must be allowed.
func TestAdmissionWebhookDryRunsAModeUpdatePatchOnlyWithUpdate(t *testing.T) {
	admin, _ := admissionClient(t)
	ns := newTestNamespace(t, admin, "adm")
	newIngress(t, admin, ns, "web", ns, nil)
	user := "updater-" + ns
	grantInNamespace(t, admin, ns, user, "creator", rbacv1.PolicyRule{
		APIGroups: []string{"ipam.runetes.dev"}, Resources: []string{"allowlistpatches"}, Verbs: []string{"create", "get", "delete"},
	})
	grantInNamespace(t, admin, ns, user, "ingresses", rbacv1.PolicyRule{
		APIGroups: []string{"networking.k8s.io"}, Resources: []string{"ingresses"}, Verbs: []string{"get", "list", "patch"},
	})
	limited, seen := userClient(t, user)
	create := func(name string) []string {
		t.Helper()
		obj := decodeObject(t, `
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListPatch
metadata: {name: `+name+`, namespace: `+ns+`}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  mode: Update
  patch:
    spec:
      ingressClassName: '"Not A Valid Name"'`)
		seen.take()
		require.NoError(t, limited.Create(context.Background(), obj))
		return seen.take()
	}

	t.Run("a requester who may patch but not update gets no dry-run", func(t *testing.T) {
		eventually(t, "the grant takes effect", func() error {
			got := create(testID("no-update"))
			if anyWarning(got, "dry-run update to") || anyWarning(got, "dry-run update of") {
				return assert.AnError
			}
			if !anyWarning(got, "the requester may not update ingresses.networking.k8s.io") {
				return assert.AnError
			}
			return nil
		})
	})

	grantInNamespace(t, admin, ns, user, "ingresses-update", rbacv1.PolicyRule{
		APIGroups: []string{"networking.k8s.io"}, Resources: []string{"ingresses"}, Verbs: []string{"update"},
	})

	t.Run("a requester who may update gets the dry-run of the update", func(t *testing.T) {
		eventually(t, "the grant takes effect", func() error {
			if got := create(testID("update")); !anyWarning(got, "dry-run update of Ingress "+ns+"/web") {
				return assert.AnError
			}
			return nil
		})
	})
}

// TestWarningsAreCutOnACharacterBoundary verifies a long warning of multi-byte characters is cut
// where a character starts, so the API server gets valid UTF-8.
func TestWarningsAreCutOnACharacterBoundary(t *testing.T) {
	got := generic.LimitWarningsForTest([]string{strings.Repeat("é", 200)})

	require.Len(t, got, 1)
	assert.True(t, utf8.ValidString(got[0]), "%q", got[0])
	assert.LessOrEqual(t, len(got[0]), 256)
	assert.True(t, strings.HasSuffix(got[0], "..."))
}
