package generic_test

import (
	admissionv1 "k8s.io/api/admission/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
)

// testSchemeFor is the scheme of the manager of the admission tests, which has no *testing.T yet when
// it is built.
func testSchemeFor() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(ipamv1alpha1.AddToScheme(s))
	return s
}

func rawJSON(src string) apiextensionsv1.JSON { return apiextensionsv1.JSON{Raw: []byte(src)} }

func webhookRequest(op admissionv1.Operation, kind metav1.GroupVersionKind) admission.Request {
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Operation: op, Kind: kind}}
}
