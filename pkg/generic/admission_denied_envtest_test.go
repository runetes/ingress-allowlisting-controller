package generic_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestAdmissionWebhookSkipsOnlyTheObjectTheRequesterMayNotWrite verifies a refused write does not
// end the dry-run: a ClusterAllowListGenerate that generates in two namespaces, one of them
// writable by the requester, is dry-run in that one.
func TestAdmissionWebhookSkipsOnlyTheObjectTheRequesterMayNotWrite(t *testing.T) {
	admin, _ := admissionClient(t)
	denied := newTestNamespace(t, admin, "aaa") // sorts first: the loop meets it first
	allowed := newTestNamespace(t, admin, "bbb")
	newIngress(t, admin, denied, "web", denied, nil)
	user := "cluster-" + allowed

	for name, rules := range map[string][]rbacv1.PolicyRule{
		"creator": {{APIGroups: []string{"ipam.runetes.dev"}, Resources: []string{"clusterallowlistgenerates"}, Verbs: []string{"create", "get", "delete"}}},
		"reader":  {{APIGroups: []string{"networking.k8s.io"}, Resources: []string{"ingresses"}, Verbs: []string{"get", "list"}}},
	} {
		role := name + "-" + allowed
		require.NoError(t, admin.Create(context.Background(), &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: role}, Rules: rules}))
		require.NoError(t, admin.Create(context.Background(), &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: role},
			RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: role},
			Subjects:   []rbacv1.Subject{{Kind: "User", APIGroup: "rbac.authorization.k8s.io", Name: user}},
		}))
		t.Cleanup(func() {
			_ = admin.Delete(context.Background(), &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: role}})
			_ = admin.Delete(context.Background(), &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: role}})
		})
	}
	grantInNamespace(t, admin, allowed, user, "writer", rbacv1.PolicyRule{
		APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"create", "patch"},
	})
	limited, seen := userClient(t, user)

	obj := decodeObject(t, `
apiVersion: ipam.runetes.dev/v1alpha1
kind: ClusterAllowListGenerate
metadata: {name: `+testID("two-namespaces")+`}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  foreach: '["`+denied+`", "`+allowed+`"]'
  namespace: .item
  name: '"Bad_Name"'
  template:
    apiVersion: '"v1"'
    kind: '"ConfigMap"'`)

	eventually(t, "the grants take effect", func() error {
		seen.take()
		if err := limited.Create(context.Background(), obj); err != nil {
			return err
		}
		t.Cleanup(func() { _ = admin.Delete(context.Background(), obj) })
		got := seen.take()
		if !anyWarning(got, "dry-run apply of ConfigMap "+allowed+"/Bad_Name") {
			_ = admin.Delete(context.Background(), obj)
			obj.SetResourceVersion("")
			return assert.AnError
		}
		assert.True(t, anyWarning(got, "the requester may not create configmaps in namespace "+denied), "the refused one is named: %q", got)
		assert.False(t, anyWarning(got, "dry-run apply of ConfigMap "+denied), "and not applied: %q", got)
		return nil
	})
}
