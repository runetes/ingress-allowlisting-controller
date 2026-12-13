package generic_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/openapi"

	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
	"github.com/runetes/ingress-allowlisting-controller/pkg/schemacheck"
	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

// hangingOpenAPI is an API server that never answers.
type hangingOpenAPI struct{ release chan struct{} }

func (h hangingOpenAPI) Paths() (map[string]openapi.GroupVersion, error) {
	<-h.release
	return nil, fmt.Errorf("released")
}

// hangingMapper is a REST mapper whose discovery never ends.
type hangingMapper struct {
	apimeta.RESTMapper
	release chan struct{}
}

func (h hangingMapper) RESTMapping(schema.GroupKind, ...string) (*apimeta.RESTMapping, error) {
	<-h.release
	return nil, fmt.Errorf("released")
}

type allowAll struct{}

func (allowAll) Allowed(context.Context, authenticationv1.UserInfo, authorizationv1.ResourceAttributes) (bool, error) {
	return true, nil
}

func deadlineValidator(t *testing.T, cfg generic.ValidatorConfig) *generic.Validator {
	t.Helper()
	engine, err := template.New(template.Config{Resolver: generic.CIDRSource{}, CostLimit: 100000})
	require.NoError(t, err)
	cfg.Engine = engine
	return generic.NewValidator(cfg)
}

// manyFields is an AllowListPatch with n fields to check against the schema of the Ingress.
func manyFields(t *testing.T, n int) *strings.Builder {
	t.Helper()
	var b strings.Builder
	b.WriteString(`
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListPatch
metadata: {name: many, namespace: ns}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  patch:
    metadata:
      annotations:
`)
	for i := range n {
		fmt.Fprintf(&b, "        a%d: '\"v\"'\n", i)
	}
	return &b
}

// TestAdmissionStaysWithinItsDeadlineWhenTheSchemasAreSlow verifies one deadline covers the whole
// admission whatever the number of fields, and that a slow API server is not waited for again by the
// admissions that follow.
func TestAdmissionStaysWithinItsDeadlineWhenTheSchemasAreSlow(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	v := deadlineValidator(t, generic.ValidatorConfig{
		Schemas:       schemacheck.NewLoader(hangingOpenAPI{release}, time.Minute),
		DryRunTimeout: 900 * time.Millisecond,
	})
	obj := decodeObject(t, manyFields(t, 60).String())

	start := time.Now()
	warnings, err := v.Validate(context.Background(), obj)
	first := time.Since(start)

	require.NoError(t, err)
	assert.Less(t, first, 900*time.Millisecond, "the static checks get a share of the deadline, not a wait per field")
	assert.True(t, anyWarning(warnings, "could not be read"), "%q", warnings)

	start = time.Now()
	_, err = v.Validate(context.Background(), obj)
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 900*time.Millisecond, "the same request is waited for, up to the share of the deadline")
}

// TestAdmissionDoesNotWaitForTheDiscoveryOfAKind verifies a REST mapper that hangs (discovery on a
// miss takes no context) cannot hold the admission past its deadline: neither the mapping of the
// target nor, through lookup(), the one of a kind the requester names.
func TestAdmissionDoesNotWaitForTheDiscoveryOfAKind(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	v := deadlineValidator(t, generic.ValidatorConfig{
		Mapper:        hangingMapper{release: release},
		Dynamic:       dynamicfake.NewSimpleDynamicClient(testSchemeFor()),
		Authorizer:    allowAll{},
		DryRunTimeout: 600 * time.Millisecond,
	})
	obj := decodeObject(t, `
apiVersion: ipam.runetes.dev/v1alpha1
kind: AllowListPatch
metadata: {name: hang, namespace: ns}
spec:
  targetRef: {apiVersion: networking.k8s.io/v1, kind: Ingress}
  patch:
    metadata: {labels: {a: 'lookup("example.com/v1", "Widget", "ns", "w").x'}}`)
	ctx := generic.WithRequester(context.Background(), authenticationv1.UserInfo{Username: "someone"})

	start := time.Now()
	warnings, err := v.Validate(ctx, obj)

	require.NoError(t, err)
	assert.Less(t, time.Since(start), 2*time.Second)
	assert.True(t, anyWarning(warnings, "dry-run"), "the dry-run says it was not made: %q", warnings)
}
