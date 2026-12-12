package generic_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
)

const (
	groupAnnotation        = "ipam.runetes.dev/allowlist-group"
	clusterGroupAnnotation = "ipam.runetes.dev/cluster-allowlist-group"
	whitelistAnnotation    = "nginx.ingress.kubernetes.io/whitelist-source-range"
)

// setCIDRs makes the CIDRs object ns/name hold cidrs in its status, in that order: the CIDRs
// controller is not running, the test writes what it would.
func setCIDRs(t *testing.T, c client.Client, ns, name string, cidrs ...string) {
	t.Helper()
	obj := &ipamv1alpha1.CIDRs{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
	err := c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj)
	if apierrors.IsNotFound(err) {
		create(t, c, obj)
	} else {
		require.NoError(t, err)
	}
	obj.Status = ipamv1alpha1.CIDRsStatus{CIDRs: cidrs, LastUpdate: metav1.NewTime(time.Now())}
	require.NoError(t, c.Status().Update(context.Background(), obj))
}

// setClusterCIDRs is setCIDRs for a ClusterCIDRs object.
func setClusterCIDRs(t *testing.T, c client.Client, name string, cidrs ...string) {
	t.Helper()
	obj := &ipamv1alpha1.ClusterCIDRs{ObjectMeta: metav1.ObjectMeta{Name: name}}
	err := c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj)
	if apierrors.IsNotFound(err) {
		create(t, c, obj)
	} else {
		require.NoError(t, err)
	}
	obj.Status = ipamv1alpha1.CIDRsStatus{CIDRs: cidrs, LastUpdate: metav1.NewTime(time.Now())}
	require.NoError(t, c.Status().Update(context.Background(), obj))
}

// newIngress creates an Ingress of the test scope with the annotations.
func newIngress(t *testing.T, c client.Client, ns, name, scope string, annotations map[string]string) *netv1.Ingress {
	t.Helper()
	pathType := netv1.PathTypePrefix
	ing := &netv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: scopeLabels(scope), Annotations: annotations},
		Spec: netv1.IngressSpec{Rules: []netv1.IngressRule{{
			Host: name + ".example.com",
			IngressRuleValue: netv1.IngressRuleValue{HTTP: &netv1.HTTPIngressRuleValue{Paths: []netv1.HTTPIngressPath{{
				Path: "/", PathType: &pathType,
				Backend: netv1.IngressBackend{Service: &netv1.IngressServiceBackend{Name: "web", Port: netv1.ServiceBackendPort{Number: 80}}},
			}}}},
		}}},
	}
	create(t, c, ing)
	return ing
}

func getIngress(t *testing.T, c client.Client, ns, name string) *netv1.Ingress {
	t.Helper()
	ing := &netv1.Ingress{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, ing))
	return ing
}

// whitelistOf is the allowlist annotation of an Ingress, "" when it has none.
func whitelistOf(t *testing.T, c client.Client, ns, name string) string {
	t.Helper()
	return getIngress(t, c, ns, name).Annotations[whitelistAnnotation]
}

// awaitWhitelist waits until the Ingress holds want in its allowlist annotation.
func awaitWhitelist(t *testing.T, c client.Client, ns, name, want string) {
	t.Helper()
	eventually(t, "whitelist-source-range of "+ns+"/"+name, func() error {
		if got := whitelistOf(t, c, ns, name); got != want {
			return &mismatch{got: got, want: want}
		}
		return nil
	})
}

type mismatch struct{ got, want string }

func (m *mismatch) Error() string { return "got " + m.got + ", want " + m.want }

// newPatchStatus reads the status of a ClusterAllowListPatch.
func patchStatus(t *testing.T, c client.Client, name string) ipamv1alpha1.AllowListPatchStatus {
	t.Helper()
	p := &ipamv1alpha1.ClusterAllowListPatch{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: name}, p))
	return p.Status
}

// awaitStatus waits until check accepts the status of the patch, and returns it.
func awaitStatus(t *testing.T, c client.Client, name, what string, check func(ipamv1alpha1.AllowListPatchStatus) bool) ipamv1alpha1.AllowListPatchStatus {
	t.Helper()
	var st ipamv1alpha1.AllowListPatchStatus
	eventually(t, "status of "+name+": "+what, func() error {
		st = patchStatus(t, c, name)
		if !check(st) {
			return &mismatch{got: "an other status", want: what}
		}
		return nil
	})
	return st
}

// loadBalancer creates a LoadBalancer Service of the test scope.
func newService(t *testing.T, c client.Client, ns, name, scope string, svcType corev1.ServiceType, annotations map[string]string, mutate func(*corev1.Service)) *corev1.Service {
	t.Helper()
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: scopeLabels(scope), Annotations: annotations},
		Spec: corev1.ServiceSpec{
			Type:     svcType,
			Selector: map[string]string{"app": name},
			Ports:    []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromInt(8080), Protocol: corev1.ProtocolTCP}},
		},
	}
	if mutate != nil {
		mutate(svc)
	}
	create(t, c, svc)
	return svc
}

func getService(t *testing.T, c client.Client, ns, name string) *corev1.Service {
	t.Helper()
	svc := &corev1.Service{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, svc))
	return svc
}
