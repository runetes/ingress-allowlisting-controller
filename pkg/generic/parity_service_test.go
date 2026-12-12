package generic_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

func servicePath(ns, name string) string { return "/api/v1/namespaces/" + ns + "/services/" + name }

func awaitSourceRanges(t *testing.T, ns, name string, want []string, get func() *corev1.Service) {
	t.Helper()
	eventually(t, "loadBalancerSourceRanges of "+ns+"/"+name, func() error {
		if got := get().Spec.LoadBalancerSourceRanges; !assert.ObjectsAreEqual(want, got) {
			return &mismatch{got: toString(got), want: toString(want)}
		}
		return nil
	})
}

func toString(l []string) string { return "[" + joinComma(l) + "]" }

func joinComma(l []string) string {
	out := ""
	for i, s := range l {
		if i > 0 {
			out += ","
		}
		out += s
	}
	return out
}

// TestParityServiceSourceRanges is P7 (service_controller_test.go, TestReconcileService and
// TestReconcileServiceWithClusterCIDR): loadBalancerSourceRanges is the CIDR list of the groups.
func TestParityServiceSourceRanges(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "p7")
	cluster := testID("akamai")
	setCIDRs(t, c, ns, "office", "192.168.0.0/16", "10.0.0.0/8")
	setClusterCIDRs(t, c, cluster, "23.0.0.0/12")
	newService(t, c, ns, "web", ns, corev1.ServiceTypeLoadBalancer, map[string]string{groupAnnotation: "office", clusterGroupAnnotation: cluster}, nil)
	startController(t, generic.Options{})

	create(t, c, loadSample(t, "service-source-ranges.yaml", ns))

	awaitSourceRanges(t, ns, "web", []string{"10.0.0.0/8", "192.168.0.0/16", "23.0.0.0/12"}, func() *corev1.Service { return getService(t, c, ns, "web") })
}

// TestParityServiceNotLoadBalancerSkipped is P8 (service_controller_test.go,
// TestReconcileServiceNonLoadBalancerSkipped): a Service of another type is left alone, without an
// Event.
func TestParityServiceNotLoadBalancerSkipped(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "p8")
	setCIDRs(t, c, ns, "office", "10.0.0.0/8")
	annotated := map[string]string{groupAnnotation: "office"}
	newService(t, c, ns, "internal", ns, corev1.ServiceTypeClusterIP, annotated, nil)
	newService(t, c, ns, "web", ns, corev1.ServiceTypeLoadBalancer, annotated, nil)
	run := startController(t, generic.Options{})
	mark := run.reqs.mark()

	create(t, c, loadSample(t, "service-source-ranges.yaml", ns))

	awaitSourceRanges(t, ns, "web", []string{"10.0.0.0/8"}, func() *corev1.Service { return getService(t, c, ns, "web") })
	awaitRead(t, run.reqs, mark, servicePath(ns, "internal"))
	assert.Empty(t, getService(t, c, ns, "internal").Spec.LoadBalancerSourceRanges)
	for _, w := range run.reqs.writesSince(mark) {
		assert.NotContains(t, w, "/services/internal", "a ClusterIP Service is not written")
	}
	assert.Empty(t, eventsOf(t, c, ns, "internal", "AllowlistGroupNotFound"))
	assert.Empty(t, eventsOf(t, c, ns, "internal", generic.ReasonPatchConflict))
}

// TestParityGatewayOwnedServiceSkipped is P9 (service_gateway_test.go): the Service Istio generates
// for a Gateway is not managed, found through its owner or the gateway-name label; the Service of
// Istio's classic Gateway and an ordinary one are.
func TestParityGatewayOwnedServiceSkipped(t *testing.T) {
	c := apiClient(t)
	ns := newTestNamespace(t, c, "p9")
	setClusterCIDRs(t, c, testID("akamai-unused"), "1.0.0.0/8")
	cluster := testID("akamai")
	setClusterCIDRs(t, c, cluster, "23.0.0.0/12")
	annotated := map[string]string{clusterGroupAnnotation: cluster}
	owner := func(apiVersion string) func(*corev1.Service) {
		return func(s *corev1.Service) {
			s.OwnerReferences = []metav1.OwnerReference{{APIVersion: apiVersion, Kind: "Gateway", Name: "public", UID: types.UID("00000000-0000-0000-0000-000000000001")}}
		}
	}
	newService(t, c, ns, "gateway-owned", ns, corev1.ServiceTypeLoadBalancer, annotated, owner("gateway.networking.k8s.io/v1"))
	newService(t, c, ns, "gateway-label", ns, corev1.ServiceTypeLoadBalancer, annotated, func(s *corev1.Service) {
		s.Labels["gateway.networking.k8s.io/gateway-name"] = "public"
	})
	newService(t, c, ns, "istio-classic", ns, corev1.ServiceTypeLoadBalancer, annotated, owner("networking.istio.io/v1"))
	newService(t, c, ns, "ordinary", ns, corev1.ServiceTypeLoadBalancer, annotated, nil)
	run := startController(t, generic.Options{})
	mark := run.reqs.mark()

	create(t, c, loadSample(t, "service-source-ranges.yaml", ns))

	for _, managed := range []string{"istio-classic", "ordinary"} {
		awaitSourceRanges(t, ns, managed, []string{"23.0.0.0/12"}, func() *corev1.Service { return getService(t, c, ns, managed) })
	}
	for _, skipped := range []string{"gateway-owned", "gateway-label"} {
		awaitRead(t, run.reqs, mark, servicePath(ns, skipped))
		assert.Empty(t, getService(t, c, ns, skipped).Spec.LoadBalancerSourceRanges, "a Gateway's Service must not get loadBalancerSourceRanges")
	}
}
