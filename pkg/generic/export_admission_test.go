package generic

import (
	"context"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
)

// LimitWarningsForTest exposes limitWarnings to the tests of package generic_test.
var LimitWarningsForTest = limitWarnings

// NewBoundedMapperForTest is the mapper an admission gives its dry-run, over inner.
func NewBoundedMapperForTest(ctx context.Context, inner apimeta.RESTMapper) apimeta.RESTMapper {
	return newBoundedMapper(ctx, inner, NewValidator(ValidatorConfig{}).flights)
}

// NewBoundedMapperFactoryForTest returns what makes the mapper of each admission of one Validator:
// they share the discoveries in flight, as the admissions of a webhook do.
func NewBoundedMapperFactoryForTest(inner apimeta.RESTMapper) func(context.Context) apimeta.RESTMapper {
	flights := NewValidator(ValidatorConfig{}).flights
	return func(ctx context.Context) apimeta.RESTMapper { return newBoundedMapper(ctx, inner, flights) }
}
