package v1alpha1_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	schemacel "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

// allowListCRD is one of the four allowlist-patch CRDs loaded the way the API server sees it.
type allowListCRD struct {
	file       string
	kind       string
	scope      apiextensionsv1.ResourceScope
	generates  bool // AllowListGenerate kinds, as opposed to AllowListPatch kinds
	structural *schema.Structural
	validator  crdvalidation.SchemaValidator
	crd        apiextensionsv1.CustomResourceDefinition
}

var allowListCRDs = []allowListCRD{
	{file: "ipam.runetes.dev_allowlistpatches.yaml", kind: "AllowListPatch", scope: apiextensionsv1.NamespaceScoped},
	{file: "ipam.runetes.dev_clusterallowlistpatches.yaml", kind: "ClusterAllowListPatch", scope: apiextensionsv1.ClusterScoped},
	{file: "ipam.runetes.dev_allowlistgenerates.yaml", kind: "AllowListGenerate", scope: apiextensionsv1.NamespaceScoped, generates: true},
	{file: "ipam.runetes.dev_clusterallowlistgenerates.yaml", kind: "ClusterAllowListGenerate", scope: apiextensionsv1.ClusterScoped, generates: true},
}

func loadAllowListCRD(t *testing.T, c allowListCRD) allowListCRD {
	t.Helper()
	b, err := os.ReadFile("../../../../config/crd/bases/" + c.file)
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(b, &c.crd))
	internal := &apiextensions.CustomResourceDefinition{}
	require.NoError(t, apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&c.crd, internal, nil))
	internal.Status.StoredVersions = []string{internal.Spec.Versions[0].Name}
	require.Empty(t, apiextensionsvalidation.ValidateCustomResourceDefinition(context.Background(), internal), "the API server would accept the CRD")
	c.structural, err = schema.NewStructural(internal.Spec.Validation.OpenAPIV3Schema)
	require.NoError(t, err)
	c.validator, _, err = crdvalidation.NewSchemaValidator(internal.Spec.Validation.OpenAPIV3Schema)
	require.NoError(t, err)
	return c
}

// object builds an object of the CRD's kind whose spec is the given map.
func (c allowListCRD) object(spec map[string]any) map[string]any {
	return map[string]any{"apiVersion": "ipam.runetes.dev/v1alpha1", "kind": c.kind,
		"metadata": map[string]any{"name": "x"}, "spec": spec}
}

// validSpec is the smallest spec the CRD accepts.
func (c allowListCRD) validSpec() map[string]any {
	spec := map[string]any{"targetRef": map[string]any{"apiVersion": "networking.k8s.io/v1", "kind": "Ingress"}}
	if c.generates {
		spec["name"] = "self.metadata.name"
		spec["template"] = map[string]any{"apiVersion": "v1", "kind": "ConfigMap"}
	} else {
		spec["patch"] = map[string]any{"metadata": map[string]any{"annotations": map[string]any{"a": "b"}}}
	}
	return spec
}

// errorsFor validates a new object with the given spec: the OpenAPI schema, then the CEL rules.
func (c allowListCRD) errorsFor(spec map[string]any) []string {
	return c.errorsForUpdate(nil, spec)
}

// errorsForUpdate validates an object with the given spec as an update of one with oldSpec (a
// create when oldSpec is nil), so the transition rules (immutability) run.
func (c allowListCRD) errorsForUpdate(oldSpec, spec map[string]any) []string {
	obj := c.object(spec)
	var out []string
	for _, err := range crdvalidation.ValidateCustomResource(nil, obj, c.validator) {
		out = append(out, err.Error())
	}
	var old any
	if oldSpec != nil {
		old = c.object(oldSpec)
	}
	validator := schemacel.NewValidator(c.structural, true, celconfig.PerCallLimit)
	errs, _ := validator.Validate(context.Background(), field.NewPath("root"), c.structural, obj, old, celconfig.RuntimeCELCostBudget)
	for _, err := range errs {
		out = append(out, err.Error())
	}
	return out
}

func forEachAllowListCRD(t *testing.T, test func(t *testing.T, c allowListCRD)) {
	for _, c := range allowListCRDs {
		t.Run(c.kind, func(t *testing.T) { test(t, loadAllowListCRD(t, c)) })
	}
}

func TestAllowListCRDsIdentity(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		assert.Equal(t, "ipam.runetes.dev", c.crd.Spec.Group)
		assert.Equal(t, c.kind, c.crd.Spec.Names.Kind)
		assert.Equal(t, c.scope, c.crd.Spec.Scope)
		require.Len(t, c.crd.Spec.Versions, 1)
		assert.Equal(t, "v1alpha1", c.crd.Spec.Versions[0].Name)
		assert.NotNil(t, c.crd.Spec.Versions[0].Subresources.Status, "status is a subresource")
	})
}

func TestAllowListCRDsAcceptTheSmallestSpec(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		assert.Empty(t, c.errorsFor(c.validSpec()))
	})
}

func TestAllowListCRDsRequireTargetRef(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		spec := c.validSpec()
		delete(spec, "targetRef")
		assert.Contains(t, c.errorsFor(spec), "spec.targetRef: Required value")

		for _, missing := range []string{"apiVersion", "kind"} {
			spec = c.validSpec()
			delete(spec["targetRef"].(map[string]any), missing)
			assert.Contains(t, c.errorsFor(spec), "spec.targetRef."+missing+": Required value")
		}
	})
}

func TestAllowListCRDsAcceptSelectorMatchAndWhen(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		spec := c.validSpec()
		spec["targetRef"].(map[string]any)["selector"] = map[string]any{
			"matchLabels":      map[string]any{"app": "web"},
			"matchExpressions": []any{map[string]any{"key": "tier", "operator": "In", "values": []any{"edge"}}},
		}
		spec["match"] = `self.metadata.annotations["ipam.runetes.dev/allowlist-group"] in cidrs.metadata.name`
		spec["when"] = `self.spec.type == "LoadBalancer"`
		assert.Empty(t, c.errorsFor(spec))
	})
}

func TestAllowListPatchOnRemoval(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		if c.generates {
			t.Skip("generated objects are always deleted: no onRemoval")
		}
		obj := c.object(c.validSpec())
		defaulting.Default(obj, c.structural)
		assert.Equal(t, "Retain", obj["spec"].(map[string]any)["onRemoval"], "Retain is the default, today's fail-closed behaviour")

		for _, value := range []string{"Retain", "Revert"} {
			spec := c.validSpec()
			spec["onRemoval"] = value
			assert.Empty(t, c.errorsFor(spec), value)
		}
		spec := c.validSpec()
		spec["onRemoval"] = "Delete"
		errs := c.errorsFor(spec)
		require.Len(t, errs, 1)
		assert.Contains(t, errs[0], "spec.onRemoval")
		assert.Contains(t, errs[0], "Retain")
		assert.Contains(t, errs[0], "Revert")
	})
}

func TestAllowListPatchRequiresPatch(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		if c.generates {
			t.Skip("patch kinds only")
		}
		spec := c.validSpec()
		delete(spec, "patch")
		assert.Contains(t, c.errorsFor(spec), "spec.patch: Required value")
	})
}

func TestAllowListPatchKeepsExpressionsAndNestedFields(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		if c.generates {
			t.Skip("patch kinds only")
		}
		spec := c.validSpec()
		spec["patch"] = map[string]any{
			"metadata": map[string]any{"annotations": map[string]any{
				"nginx.ingress.kubernetes.io/whitelist-source-range": `join(flatten(findAllCIDRS(self)), ",")`}},
			"spec": map[string]any{"loadBalancerSourceRanges": `flatten(findAllCIDRS(self))`},
		}
		assert.Empty(t, c.errorsFor(spec))
		obj := c.object(spec)
		defaulting.Default(obj, c.structural)
		assert.Equal(t, spec["patch"], obj["spec"].(map[string]any)["patch"], "a patch of any shape is kept, not pruned")
	})
}

func TestAllowListGenerateRequiresNameAndTemplate(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		if !c.generates {
			t.Skip("generate kinds only")
		}
		for _, missing := range []string{"name", "template"} {
			spec := c.validSpec()
			delete(spec, missing)
			assert.Contains(t, c.errorsFor(spec), "spec."+missing+": Required value")
		}
	})
}

func TestAllowListGenerateAcceptsForeachAndGroupBy(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		if !c.generates {
			t.Skip("generate kinds only")
		}
		spec := c.validSpec()
		spec["foreach"] = `self.spec.rules`
		spec["template"] = map[string]any{
			"apiVersion": "security.istio.io/v1",
			"kind":       "AuthorizationPolicy",
			"spec":       map[string]any{"rules": []any{map[string]any{"from": []any{map[string]any{"source": map[string]any{"remoteIpBlocks": `flatten(findAllCIDRS(self))`}}}}}},
		}
		assert.Empty(t, c.errorsFor(spec))
		obj := c.object(spec)
		defaulting.Default(obj, c.structural)
		assert.Equal(t, spec["template"], obj["spec"].(map[string]any)["template"], "a template of any shape is kept, not pruned")
	})
}

// A namespaced kind writes only in its own namespace, so only the cluster kind uses a namespace. The
// namespaced kind has the field too, documented as unsupported: without it the API server would prune
// a value without a word, and the controller could not refuse it (Invalid, nothing written).
func TestAllowListGenerateNamespaceOnlyUsedByClusterKind(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		if !c.generates {
			t.Skip("generate kinds only")
		}
		field, has := c.structural.Properties["spec"].Properties["namespace"]
		require.True(t, has)
		if c.scope != apiextensionsv1.ClusterScoped {
			assert.Contains(t, field.Description, "not supported")
		}
	})
}

func TestAllowListCRDsStatusShape(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		status := c.structural.Properties["status"]
		for _, name := range []string{"conditions", "matchedTargets", "outputs", "observedGeneration", c.trackingField()} {
			assert.Contains(t, status.Properties, name)
		}
		other := "generated"
		if c.generates {
			other = "patched"
		}
		assert.NotContains(t, status.Properties, other)
	})
}

// trackingField is the status list of the objects the kind patched or generated.
func (c allowListCRD) trackingField() string {
	if c.generates {
		return "generated"
	}
	return "patched"
}

// statusErrors validates the object with the given status; the status is a subresource so the API
// server validates it with the same schema.
func (c allowListCRD) statusErrors(status map[string]any) []string {
	obj := c.object(c.validSpec())
	obj["status"] = status
	var out []string
	for _, err := range crdvalidation.ValidateCustomResource(nil, obj, c.validator) {
		out = append(out, err.Error())
	}
	return out
}

func (c allowListCRD) trackedObject() map[string]any {
	entry := map[string]any{"apiVersion": "networking.k8s.io/v1", "kind": "Ingress", "namespace": "web",
		"name": "web", "uid": "6b8a2f0e-0000-0000-0000-000000000001", "observedGeneration": 3,
		"resourceVersion": "42", "lastApplied": "2026-12-12T10:00:00Z", "state": "Applied", "hash": "sha256:abc"}
	if c.generates {
		entry["source"] = "HTTPRoute/web/web#rules/0"
		entry["group"] = "merge-key"
	}
	return entry
}

func TestAllowListCRDsTrackObjectsInStatus(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		status := map[string]any{c.trackingField(): []any{c.trackedObject()}, "matchedTargets": 1, "outputs": 1}
		assert.Empty(t, c.statusErrors(status))

		obj := c.object(c.validSpec())
		obj["status"] = status
		defaulting.Default(obj, c.structural)
		assert.Equal(t, status[c.trackingField()], obj["status"].(map[string]any)[c.trackingField()], "entries are kept as written")
	})
}

func TestAllowListCRDsTrackedObjectRequiresIdentity(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		for _, missing := range []string{"apiVersion", "kind", "name", "uid", "state"} {
			entry := c.trackedObject()
			delete(entry, missing)
			assert.Contains(t, c.statusErrors(map[string]any{c.trackingField(): []any{entry}}),
				"status."+c.trackingField()+"[0]."+missing+": Required value", missing)
		}
		entry := c.trackedObject()
		delete(entry, "namespace")
		assert.Empty(t, c.statusErrors(map[string]any{c.trackingField(): []any{entry}}), "a cluster-scoped object has no namespace")
	})
}

func TestAllowListCRDsTrackedObjectState(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		states := []string{"Applied", "Conflict"}
		if !c.generates {
			states = append(states, "Reverted")
		}
		for _, state := range states {
			entry := c.trackedObject()
			entry["state"] = state
			assert.Empty(t, c.statusErrors(map[string]any{c.trackingField(): []any{entry}}), state)
		}
		bad := []string{"Pending"}
		if c.generates {
			bad = append(bad, "Reverted")
		}
		for _, state := range bad {
			entry := c.trackedObject()
			entry["state"] = state
			errs := c.statusErrors(map[string]any{c.trackingField(): []any{entry}})
			if assert.Len(t, errs, 1, state) {
				assert.Contains(t, errs[0], "state")
			}
		}
	})
}

func TestAllowListCRDsCapTrackedObjects(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		list := func(n int) []any {
			out := make([]any, n)
			for i := range out {
				out[i] = c.trackedObject()
			}
			return out
		}
		assert.Empty(t, c.statusErrors(map[string]any{c.trackingField(): list(v1alpha1.MaxTrackedObjects)}))
		errs := c.statusErrors(map[string]any{c.trackingField(): list(v1alpha1.MaxTrackedObjects + 1)})
		if assert.Len(t, errs, 1) {
			assert.Contains(t, errs[0], "status."+c.trackingField())
			assert.Contains(t, errs[0], "Too many")
		}
	})
}

func (c allowListCRD) withTargetRef(key, value string) map[string]any {
	spec := c.validSpec()
	spec["targetRef"].(map[string]any)[key] = value
	return spec
}

func TestAllowListCRDsTargetRefShape(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		for _, apiVersion := range []string{"v1", "networking.k8s.io/v1", "gateway.networking.k8s.io/v1beta1", "traefik.io/v1alpha1"} {
			assert.Empty(t, c.errorsFor(c.withTargetRef("apiVersion", apiVersion)), apiVersion)
		}
		for _, apiVersion := range []string{"networking.k8s.io/", "/v1", "a/b/c", "net working/v1", "v1 "} {
			errs := c.errorsFor(c.withTargetRef("apiVersion", apiVersion))
			if assert.Len(t, errs, 1, apiVersion) {
				assert.Contains(t, errs[0], "spec.targetRef.apiVersion")
				assert.Contains(t, errs[0], "[group/]version")
			}
		}
		for _, kind := range []string{"Ingress", "HTTPRoute", "AuthorizationPolicy"} {
			assert.Empty(t, c.errorsFor(c.withTargetRef("kind", kind)), kind)
		}
		for _, kind := range []string{"ingress", "Ingress ", "networking/Ingress", "1Ingress", "Ingress-v1"} {
			errs := c.errorsFor(c.withTargetRef("kind", kind))
			if assert.Len(t, errs, 1, kind) {
				assert.Contains(t, errs[0], "spec.targetRef.kind")
				assert.Contains(t, errs[0], "CamelCase")
			}
		}
	})
}

func TestAllowListCRDsTargetRefKindIsImmutable(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		assert.Empty(t, c.errorsForUpdate(c.validSpec(), c.validSpec()), "an update that leaves targetRef alone")

		changed := c.validSpec()
		changed["targetRef"].(map[string]any)["selector"] = map[string]any{"matchLabels": map[string]any{"a": "b"}}
		assert.Empty(t, c.errorsForUpdate(c.validSpec(), changed), "the selector may change")

		for key, value := range map[string]string{"kind": "Service", "apiVersion": "networking.k8s.io/v2"} {
			errs := c.errorsForUpdate(c.validSpec(), c.withTargetRef(key, value))
			if assert.Len(t, errs, 1, key) {
				assert.Contains(t, errs[0], "spec.targetRef."+key)
				assert.Contains(t, errs[0], "immutable")
			}
		}
	})
}

func TestAllowListCRDsRefuseEmptyExpressions(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		for _, key := range []string{"match", "when"} {
			spec := c.validSpec()
			spec[key] = ""
			errs := c.errorsFor(spec)
			if assert.NotEmpty(t, errs, key) {
				assert.Contains(t, errs[0], "spec."+key)
			}
		}
	})
}

func TestAllowListGenerateForeachExcludesGroupBy(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		if !c.generates {
			t.Skip("generate kinds only")
		}
		for _, only := range []string{"foreach", "groupBy"} {
			spec := c.validSpec()
			spec[only] = "self.metadata.name"
			assert.Empty(t, c.errorsFor(spec), only)
		}
		spec := c.validSpec()
		spec["foreach"] = "self.spec.rules"
		spec["groupBy"] = "self.metadata.name"
		errs := c.errorsFor(spec)
		if assert.Len(t, errs, 1) {
			assert.Contains(t, errs[0], "spec")
			assert.Contains(t, errs[0], "foreach and groupBy are exclusive")
		}
		for _, key := range []string{"foreach", "groupBy"} {
			spec = c.validSpec()
			spec[key] = ""
			assert.NotEmpty(t, c.errorsFor(spec), key+" must not be empty")
		}
	})
}

func TestAllowListPatchMode(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		if c.generates {
			t.Skip("patch kinds only")
		}
		obj := c.object(c.validSpec())
		defaulting.Default(obj, c.structural)
		assert.Equal(t, "Apply", obj["spec"].(map[string]any)["mode"], "Apply is the default: server-side apply")

		spec := c.validSpec()
		spec["mode"] = "Update"
		assert.Empty(t, c.errorsFor(spec))
		spec["mode"] = "Merge"
		errs := c.errorsFor(spec)
		require.Len(t, errs, 1)
		assert.Contains(t, errs[0], "spec.mode")
	})
}

func TestAllowListPatchModeCannotChange(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		if c.generates {
			t.Skip("patch kinds only")
		}
		with := func(mode string) map[string]any {
			spec := c.validSpec()
			spec["mode"] = mode
			if mode == "Update" {
				spec["revert"] = map[string]any{"metadata": map[string]any{"annotations": map[string]any{"a": "null"}}}
			}
			return spec
		}

		assert.Empty(t, c.errorsForUpdate(with("Update"), with("Update")), "an edit that keeps the mode")
		assert.Empty(t, c.errorsForUpdate(with("Apply"), with("Apply")))
		for _, change := range [][2]string{{"Apply", "Update"}, {"Update", "Apply"}} {
			errs := c.errorsForUpdate(with(change[0]), with(change[1]))
			assert.Contains(t, strings.Join(errs, "\n"), "mode cannot change", change[0]+" to "+change[1])
		}
	})
}

func TestAllowListPatchRevertNeedsModeUpdate(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		if c.generates {
			t.Skip("patch kinds only")
		}
		revert := map[string]any{"spec": map[string]any{"rules": "self.spec.rules"}}

		spec := c.validSpec()
		spec["revert"] = revert
		assert.Contains(t, strings.Join(c.errorsFor(spec), "\n"), "revert is only for mode Update", "no mode is Apply")
		spec["mode"] = "Apply"
		assert.Contains(t, strings.Join(c.errorsFor(spec), "\n"), "revert is only for mode Update")

		spec["mode"] = "Update"
		assert.Empty(t, c.errorsFor(spec))
		spec["onRemoval"] = "Revert"
		assert.Empty(t, c.errorsFor(spec))
		obj := c.object(spec)
		defaulting.Default(obj, c.structural)
		assert.Equal(t, revert, obj["spec"].(map[string]any)["revert"], "a revert of any shape is kept, not pruned")
	})
}

func TestAllowListPatchUpdateWithRevertOnRemovalNeedsARevert(t *testing.T) {
	forEachAllowListCRD(t, func(t *testing.T, c allowListCRD) {
		if c.generates {
			t.Skip("patch kinds only")
		}
		spec := c.validSpec()
		spec["mode"] = "Update"
		spec["onRemoval"] = "Revert"
		assert.Contains(t, strings.Join(c.errorsFor(spec), "\n"), "needs spec.revert")

		spec["onRemoval"] = "Retain"
		assert.Empty(t, c.errorsFor(spec), "Retain takes nothing back")
		spec = c.validSpec()
		spec["onRemoval"] = "Revert"
		assert.Empty(t, c.errorsFor(spec), "mode Apply gives back what it owns by itself")
	})
}

func TestConditionTypes(t *testing.T) {
	assert.Equal(t, "StatusTruncated", v1alpha1.ConditionStatusTruncated)
	assert.Equal(t, "Invalid", v1alpha1.ConditionInvalid)
}

// lastApplied is optional: an entry that was never written serializes without it, not as null.
func TestTrackedObjectWithoutLastAppliedHasNoNull(t *testing.T) {
	b, err := json.Marshal(v1alpha1.PatchedObject{TrackedObject: v1alpha1.TrackedObject{APIVersion: "v1", Kind: "Service", Name: "s", UID: "u"}, State: v1alpha1.TrackedObjectApplied})
	require.NoError(t, err)
	assert.NotContains(t, string(b), "lastApplied")
}
