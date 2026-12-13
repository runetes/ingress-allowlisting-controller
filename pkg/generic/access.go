package generic

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	authorizationclient "k8s.io/client-go/kubernetes/typed/authorization/v1"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
)

// DefaultRBACRetry is how soon an object whose permissions are missing is checked again.
const DefaultRBACRetry = 30 * time.Second

// Access is what a reconciler needs to do with one kind: the verbs, in a namespace or, with an empty
// Namespace, in every one (a watch is always cluster wide, whatever the scope of the object).
type Access struct {
	Kind      schema.GroupVersionKind
	Namespace string
	Verbs     []string
}

// AccessRequirer is implemented by a Reconciler that needs permissions beyond the ones on its
// targets, which the Supervisor knows: the kind the generate controller creates. The Supervisor
// checks them before it registers the controller.
type AccessRequirer interface {
	RequiredAccess() []Access
}

// AccessReviewer says whether the controller itself may do something: a SelfSubjectAccessReview.
type AccessReviewer interface {
	Allowed(ctx context.Context, attrs authorizationv1.ResourceAttributes) (bool, error)
}

// SelfSubjectAccess asks the API server through SelfSubjectAccessReviews, the way the startup RBAC
// check of the hard-coded writers does.
type SelfSubjectAccess struct {
	Client authorizationclient.SelfSubjectAccessReviewInterface
}

// Allowed implements AccessReviewer.
func (s SelfSubjectAccess) Allowed(ctx context.Context, attrs authorizationv1.ResourceAttributes) (bool, error) {
	review, err := s.Client.Create(ctx, &authorizationv1.SelfSubjectAccessReview{
		Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &attrs},
	}, metav1.CreateOptions{})
	if err != nil {
		return false, err
	}
	return review.Status.Allowed, nil
}

// Permission is one verb on one resource, in one namespace or in every one.
type Permission struct {
	Group, Resource, Namespace, Verb string
}

func (p Permission) String() string {
	resource := p.Resource
	if p.Group != "" {
		resource += "." + p.Group
	}
	if p.Namespace != "" {
		return fmt.Sprintf("%s %s in namespace %s", p.Verb, resource, p.Namespace)
	}
	return fmt.Sprintf("%s %s", p.Verb, resource)
}

// requiredAccess is what the controller of obj does with the cluster: it watches (and lists, and
// reads) the targets in every namespace, since the informer of a kind is cluster wide, a patch kind
// patches them, and a generate kind watches, reads, creates, patches and deletes what it generates.
// The writes are in the namespace of the object for a namespaced kind, anywhere for a cluster kind.
func requiredAccess(obj Object, rec any) []Access {
	writes := ""
	if obj.Kind.Namespaced() {
		writes = obj.Key.Namespace
	}
	reads := []string{"get", "list", "watch"}
	// Every controller watches the CIDRs and ClusterCIDRs objects (mapCIDRs), cluster wide.
	access := []Access{
		{Kind: obj.Target, Verbs: reads},
		{Kind: ipamv1alpha1.GroupVersion.WithKind("CIDRs"), Verbs: reads},
		{Kind: ipamv1alpha1.GroupVersion.WithKind("ClusterCIDRs"), Verbs: reads},
	}
	if obj.Kind.IsPatch() {
		// Mode Apply writes with patch (server-side apply), mode Update with update.
		verb := "patch"
		if obj.Patch.Mode == ipamv1alpha1.PatchModeUpdate {
			verb = "update"
		}
		access = append(access, Access{Kind: obj.Target, Namespace: writes, Verbs: []string{verb}})
	}
	if r, ok := rec.(AccessRequirer); ok {
		access = append(access, r.RequiredAccess()...)
	}
	return access
}

// missingPermissions asks for each verb of each kind of access and returns the ones the controller
// lacks, sorted. A kind the mapper does not know is a no-match error; any other failure to ask
// is returned as an error, and is no proof that a permission is missing.
func missingPermissions(ctx context.Context, reviewer AccessReviewer, mapper apimeta.RESTMapper, access []Access) ([]Permission, error) {
	var wanted []Permission
	for _, a := range access {
		m, err := mapper.RESTMapping(a.Kind.GroupKind(), a.Kind.Version)
		if err != nil {
			return nil, fmt.Errorf("map %s: %w", a.Kind, err)
		}
		for _, verb := range a.Verbs {
			p := Permission{Group: m.Resource.Group, Resource: m.Resource.Resource, Namespace: a.Namespace, Verb: verb}
			if !slices.Contains(wanted, p) {
				wanted = append(wanted, p)
			}
		}
	}
	var missing []Permission
	for _, p := range wanted {
		allowed, err := reviewer.Allowed(ctx, authorizationv1.ResourceAttributes{
			Group: p.Group, Resource: p.Resource, Namespace: p.Namespace, Verb: p.Verb,
		})
		if err != nil {
			return nil, fmt.Errorf("ask whether the controller may %s: %w", p, err)
		}
		if !allowed {
			missing = append(missing, p)
		}
	}
	slices.SortFunc(missing, func(a, b Permission) int { return strings.Compare(a.String(), b.String()) })
	return missing, nil
}

// invalidSelector is the error of a start refused because spec.targetRef.selector cannot be read.
type invalidSelector struct{ error }

// invalidSelectorReason is the reason of the Invalid condition the Supervisor sets for it.
const invalidSelectorReason = "InvalidSelector"

// accessCheckFailed is the error of a start refused because the permissions could not be asked.
type accessCheckFailed struct{ error }

// permissionsMissing is the error of a start refused for want of permissions.
type permissionsMissing []Permission

func (e permissionsMissing) Error() string {
	list := make([]string, len(e))
	for i, p := range e {
		list[i] = p.String()
	}
	return "the controller lacks permissions: " + strings.Join(list, ", ")
}
