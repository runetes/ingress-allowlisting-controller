package generic

import (
	"context"
	"fmt"
	"slices"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	authorizationclient "k8s.io/client-go/kubernetes/typed/authorization/v1"

	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

// The dry-run of the webhook reads and applies with the controller's credentials, which are broader
// than the requester's. So that it never shows a requester what they could not read, or tries
// writes they could not make, every read and write it makes is first authorized for the requester
// (a SubjectAccessReview built from the user of the admission request); what is not allowed is
// skipped, with a warning that names the missing permission and nothing of the object.

// RequesterAuthorizer says whether a user may do something: a SubjectAccessReview.
type RequesterAuthorizer interface {
	Allowed(ctx context.Context, user authenticationv1.UserInfo, attrs authorizationv1.ResourceAttributes) (bool, error)
}

// SubjectAccess asks the API server through SubjectAccessReviews (create on
// subjectaccessreviews.authorization.k8s.io).
type SubjectAccess struct {
	Client authorizationclient.SubjectAccessReviewInterface
}

// Allowed implements RequesterAuthorizer.
func (s SubjectAccess) Allowed(ctx context.Context, user authenticationv1.UserInfo, attrs authorizationv1.ResourceAttributes) (bool, error) {
	extra := make(map[string]authorizationv1.ExtraValue, len(user.Extra))
	for k, v := range user.Extra {
		extra[k] = authorizationv1.ExtraValue(v)
	}
	review, err := s.Client.Create(ctx, &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			ResourceAttributes: &attrs, User: user.Username, Groups: user.Groups, UID: user.UID, Extra: extra,
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return false, err
	}
	return review.Status.Allowed, nil
}

type requesterKey struct{}

// WithRequester returns a context that carries the user of the admission request.
func WithRequester(ctx context.Context, user authenticationv1.UserInfo) context.Context {
	return context.WithValue(ctx, requesterKey{}, user)
}

// can reports whether the requester may do verb on the resource in namespace ns ("" for every
// namespace or a cluster-scoped kind). Without an authorizer or a requester nothing is allowed. An
// answer is kept for the admission, so a permission is asked once.
func (a *admission) can(ctx context.Context, verb string, gr schema.GroupResource, ns string) bool {
	user, ok := ctx.Value(requesterKey{}).(authenticationv1.UserInfo)
	if !ok || a.v.cfg.Authorizer == nil {
		return false
	}
	key := verb + "|" + gr.String() + "|" + ns
	if allowed, known := a.access[key]; known {
		return allowed
	}
	allowed, err := a.v.cfg.Authorizer.Allowed(ctx, user, authorizationv1.ResourceAttributes{
		Verb: verb, Group: gr.Group, Resource: gr.Resource, Namespace: ns,
	})
	if err != nil {
		allowed = false // not known: not allowed
	}
	if a.access == nil {
		a.access = map[string]bool{}
	}
	a.access[key] = allowed
	return allowed
}

// canAll is can for several verbs; it warns once of the first one that is missing.
func (a *admission) canAll(ctx context.Context, gr schema.GroupResource, ns string, verbs ...string) bool {
	for _, v := range verbs {
		if !a.can(ctx, v, gr, ns) {
			scope := "in every namespace"
			if ns != "" {
				scope = "in namespace " + ns
			}
			if key := v + "|" + gr.String() + "|" + ns; a.refused[key] {
				return false // said once
			} else {
				if a.refused == nil {
					a.refused = map[string]bool{}
				}
				a.refused[key] = true
			}
			a.warn("dry-run skipped: the requester may not %s %s %s", v, gr, scope)
			return false
		}
	}
	return true
}

// neverRead are the kinds the dry-run never reads or writes, whoever asks: they hold credentials.
var neverRead = []schema.GroupKind{{Kind: "Secret"}}

// authorizedLookup is the lookup() of a dry-run: it reads an object only when the requester may get
// it, and answers with what the requester may not see as an error that holds none of it.
type authorizedLookup struct {
	inner template.Lookuper
	a     *admission
}

func (l authorizedLookup) Lookup(ctx context.Context, apiVersion, kind, namespace, name string) (map[string]any, error) {
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return nil, fmt.Errorf("apiVersion %q: %w", apiVersion, err)
	}
	if slices.Contains(neverRead, schema.GroupKind{Group: gv.Group, Kind: kind}) {
		return nil, fmt.Errorf("%s objects cannot be looked up: they hold credentials", kind)
	}
	mapping, err := l.a.obj.Deps.Mapper.RESTMapping(schema.GroupKind{Group: gv.Group, Kind: kind}, gv.Version)
	if err != nil {
		return nil, err
	}
	if !l.a.can(ctx, "get", mapping.Resource.GroupResource(), namespace) {
		return nil, fmt.Errorf("the requester may not get %s in namespace %q: not read by the dry-run", mapping.Resource.GroupResource(), namespace)
	}
	return l.inner.Lookup(ctx, apiVersion, kind, namespace, name)
}
