package generic

import (
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
)

func TestInformerSelectorIsWhatTheLabelsPartSelects(t *testing.T) {
	cases := []struct {
		name     string
		selector *metav1.LabelSelector
		want     string
	}{
		{"none selects everything: no selector on the informer", nil, ""},
		{"an empty one too", &metav1.LabelSelector{}, ""},
		{"labels", &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}, "app=web"},
		{"expressions", &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
			{Key: "tier", Operator: metav1.LabelSelectorOpIn, Values: []string{"edge", "front"}},
			{Key: "legacy", Operator: metav1.LabelSelectorOpDoesNotExist},
		}}, "!legacy,tier in (edge,front)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sel, err := informerSelector(ipamv1alpha1.TargetRef{Selector: tc.selector})
			assert.NoError(t, err)
			if tc.want == "" {
				assert.Nil(t, sel, "labels.Nothing() and labels.Everything() both stringify to empty: no option is passed")
				return
			}
			if assert.NotNil(t, sel) {
				assert.Equal(t, tc.want, sel.String())
			}
		})
	}
}

// An invalid selector is an error, never "no filter": a controller must not watch every object of
// the kind for want of a selector it could not read.
func TestInvalidInformerSelectorIsAnError(t *testing.T) {
	sel, err := informerSelector(ipamv1alpha1.TargetRef{Selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
		{Key: "tier", Operator: "Contains"},
	}}})
	assert.Error(t, err)
	assert.Nil(t, sel)
}

// A targetRef without a selector is documented to leave every object of the kind a candidate.
func TestNoSelectorSelectsEveryTarget(t *testing.T) {
	obj := Object{Targeting: ipamv1alpha1.AllowListTargeting{TargetRef: ipamv1alpha1.TargetRef{Kind: "Ingress"}}}
	target := &unstructured.Unstructured{}
	target.SetLabels(map[string]string{"a": "b"})

	assert.True(t, newTargetSet(obj, CIDRSource{}).selects(target))
	assert.True(t, newTargetSet(obj, CIDRSource{}).selects(&unstructured.Unstructured{}), "not even a label")
}
