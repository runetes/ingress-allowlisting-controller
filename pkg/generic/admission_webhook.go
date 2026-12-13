package generic

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
	"unicode/utf8"

	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	authorizationclient "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrladmission "sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/schemacheck"
)

// ValidatePath is the path the validating webhook of the four kinds is served on.
const ValidatePath = "/validate-allowlist"

// DefaultSchemaTTL is how long the list of OpenAPI documents of the API server is kept: a CRD
// installed later is found within it.
const DefaultSchemaTTL = 2 * time.Minute

// Warnings of one admission: kubectl shows them all, and the API server drops what is longer than
// maxWarningLength.
const (
	maxWarnings      = 10
	maxWarningLength = 256
)

// The webhook asks whether the requester may do what its dry-run does, with the controller's
// credentials.
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create

// SetupWebhook serves the validating webhook of the four kinds from the webhook server of mgr. The
// server is not tied to the leader election, so every replica answers. The caller configures the
// server (port, certificates) on the manager.
func SetupWebhook(mgr ctrl.Manager, opts Options) error {
	engine, cidrs, prefix, err := newEngine(mgr, opts)
	if err != nil {
		return err
	}
	dyn := opts.Dynamic
	if dyn == nil {
		if dyn, err = dynamic.NewForConfig(mgr.GetConfig()); err != nil {
			return fmt.Errorf("generic: build the dynamic client: %w", err)
		}
	}
	// The schemas are read by calls nobody can cancel: the client's own timeout ends them.
	discoveryConfig := rest.CopyConfig(mgr.GetConfig())
	discoveryConfig.Timeout = 10 * time.Second
	disco, err := discovery.NewDiscoveryClientForConfig(discoveryConfig)
	if err != nil {
		return fmt.Errorf("generic: build the discovery client: %w", err)
	}
	ttl := opts.SchemaTTL
	if ttl <= 0 {
		ttl = DefaultSchemaTTL
	}
	authz, err := authorizationclient.NewForConfig(mgr.GetConfig())
	if err != nil {
		return fmt.Errorf("generic: build the authorization client: %w", err)
	}
	v := NewValidator(ValidatorConfig{
		Authorizer:    SubjectAccess{Client: authz.SubjectAccessReviews()},
		DryRunTimeout: opts.DryRunTimeout,
		Engine:        engine, CIDRs: cidrs, AnnotationPrefix: prefix, ManagedBy: ManagedByValue(opts.NamePrefix),
		Schemas: schemacheck.NewLoader(disco.OpenAPIV3(), ttl),
		Dynamic: dyn, Mapper: mgr.GetRESTMapper(),
	})
	mgr.GetWebhookServer().Register(ValidatePath, &ctrladmission.Webhook{Handler: NewAdmissionHandler(v, ctrladmission.NewDecoder(mgr.GetScheme()))})
	return nil
}

// NewAdmissionHandler serves the AdmissionReviews of the four kinds with v. An object that does not
// pass is refused with the Invalid status of the Validator, which cites every field path. An update
// that leaves the spec as it was, and an object being deleted, are admitted unchecked: an object
// that became invalid since (a CRD it targets was removed) can still be labelled, edited around its
// spec and deleted.
func NewAdmissionHandler(v *Validator, decoder ctrladmission.Decoder) ctrladmission.Handler {
	return &admissionHandler{v: v, decoder: decoder}
}

type admissionHandler struct {
	v       *Validator
	decoder ctrladmission.Decoder
}

func (h *admissionHandler) Handle(ctx context.Context, req ctrladmission.Request) ctrladmission.Response {
	if req.Operation != admissionv1.Create && req.Operation != admissionv1.Update {
		return ctrladmission.Allowed("")
	}
	if req.Kind.Group != ipamv1alpha1.GroupVersion.Group {
		return ctrladmission.Errored(http.StatusBadRequest, fmt.Errorf("%s is not a kind of %s", req.Kind, ipamv1alpha1.GroupVersion.Group))
	}
	kind := Kind(req.Kind.Kind)
	if !isKind(kind) {
		return ctrladmission.Errored(http.StatusBadRequest, fmt.Errorf("%s is not one of the allowlist patch and generate kinds", req.Kind.Kind))
	}
	obj := newAPIObject(kind)
	if err := h.decoder.Decode(req, obj); err != nil {
		return ctrladmission.Errored(http.StatusBadRequest, err)
	}
	if kind.Namespaced() {
		obj.SetNamespace(req.Namespace) // the namespace of the request is the one the object is written in
	}
	if obj.GetDeletionTimestamp() != nil {
		return ctrladmission.Allowed("")
	}
	if req.Operation == admissionv1.Update {
		old := newAPIObject(kind)
		if err := h.decoder.DecodeRaw(req.OldObject, old); err != nil {
			return ctrladmission.Errored(http.StatusBadRequest, err)
		}
		if equality.Semantic.DeepEqual(specOf(old), specOf(obj)) {
			return ctrladmission.Allowed("")
		}
	}
	warnings, err := h.v.Validate(WithRequester(ctx, req.UserInfo), obj)
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		st := status.Status()
		return ctrladmission.Response{AdmissionResponse: admissionv1.AdmissionResponse{Allowed: false, Result: &st, Warnings: limitWarnings(warnings)}}
	}
	if err != nil {
		return ctrladmission.Errored(http.StatusInternalServerError, err)
	}
	return ctrladmission.Allowed("").WithWarnings(limitWarnings(warnings)...)
}

func isKind(k Kind) bool {
	for _, known := range Kinds {
		if k == known {
			return true
		}
	}
	return false
}

// specOf is the spec of an object of the four kinds.
func specOf(o client.Object) any {
	switch x := o.(type) {
	case *ipamv1alpha1.AllowListPatch:
		return x.Spec
	case *ipamv1alpha1.ClusterAllowListPatch:
		return x.Spec
	case *ipamv1alpha1.AllowListGenerate:
		return x.Spec
	case *ipamv1alpha1.ClusterAllowListGenerate:
		return x.Spec
	}
	return nil
}

func limitWarnings(w []string) []string {
	if len(w) > maxWarnings {
		w = append(w[:maxWarnings-1:maxWarnings-1], fmt.Sprintf("%d more warnings not shown", len(w)-maxWarnings+1))
	}
	out := make([]string, len(w))
	for i, s := range w {
		if len(s) > maxWarningLength {
			// Cut on a character boundary, not in the middle of an encoded one.
			cut := maxWarningLength - len("...")
			for cut > 0 && !utf8.RuneStart(s[cut]) {
				cut--
			}
			s = s[:cut] + "..."
		}
		out[i] = s
	}
	return out
}
