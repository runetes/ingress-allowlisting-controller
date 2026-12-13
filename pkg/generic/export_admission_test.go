package generic

import (
	"context"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
)

// LimitWarningsForTest exposes limitWarnings to the tests of package generic_test.
var LimitWarningsForTest = limitWarnings

// NewBoundedMapperForTest is the mapper an admission gives its dry-run, over inner.
func NewBoundedMapperForTest(ctx context.Context, inner apimeta.RESTMapper) apimeta.RESTMapper {
	return boundedMapper{RESTMapper: inner, ctx: ctx, flights: NewValidator(ValidatorConfig{}).flights}
}
