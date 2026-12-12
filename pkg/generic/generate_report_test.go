package generic

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

// What a generate controller reports about a target it cannot render is reported when it starts, not
// at every reconcile.
func TestAFailedRenderIsReportedOnce(t *testing.T) {
	rec := events.NewFakeRecorder(10)
	r := &generateReconciler{obj: Object{Deps: Deps{Events: rec}}, warned: map[types.NamespacedName]string{}}
	target := &unstructured.Unstructured{Object: map[string]any{}}
	target.SetKind("HTTPRoute")
	target.SetNamespace("ns")
	target.SetName("web")
	key := types.NamespacedName{Namespace: "ns", Name: "web"}

	r.warn(target, "NoHostnames", "RenderTemplate", "none")
	r.warn(target, "NoHostnames", "RenderTemplate", "none")
	assert.Len(t, rec.Events, 1, "the same warning again is not a new Event")

	r.warn(target, "NoHostnames", "RenderTemplate", "another message")
	assert.Len(t, rec.Events, 2, "another one is")

	r.clearWarned(key)
	r.warn(target, "NoHostnames", "RenderTemplate", "another message")
	assert.Len(t, rec.Events, 3, "and so is one after the target rendered again")
}

// The first configuration error is the one reported: a later one does not hide it.
func TestTheFirstConfigurationErrorIsKept(t *testing.T) {
	engine, err := template.New(template.Config{Resolver: CIDRSource{}, CostLimit: 1000})
	require.NoError(t, err)
	spec := &ipamv1alpha1.ClusterAllowListGenerateSpec{Namespace: "elsewhere"}
	spec.Template.Raw = []byte(`{"apiVersion":"\"v1\""}`) // no kind: a second error
	obj := Object{Kind: KindAllowListGenerate, Key: types.NamespacedName{Namespace: "ns", Name: "g"}, Generate: spec,
		Targeting: ipamv1alpha1.AllowListTargeting{TargetRef: ipamv1alpha1.TargetRef{Selector: &metav1.LabelSelector{}}}}

	r := newGenerateReconciler(GenerateConfig{Engine: engine}, obj)

	require.Error(t, r.setupErr)
	assert.Contains(t, r.setupErr.Error(), "spec.namespace", "the refused namespace, not the missing kind")
}
