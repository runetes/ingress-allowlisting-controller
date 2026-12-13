package generic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/schemacheck"
	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

// DefaultDryRunTimeout is the time the webhook spends on one object, all its reads of the cluster
// included (the schemas, the mappings of the kinds, the targets, the dry-run applies): it answers
// within the 10 seconds the API server waits by default. A third of it is for the static checks (the
// schemas), the rest for the dry-run; what is not done in time is a warning, not a refusal.
const DefaultDryRunTimeout = 6 * time.Second

// ValidatorConfig configures a Validator.
type ValidatorConfig struct {
	// Engine compiles the expressions: the engine of the controllers, with their cost limit.
	Engine *template.Engine
	// CIDRs resolves the groups a target names, to render the objects against the current targets.
	CIDRs CIDRSource
	// Schemas gives the OpenAPI schema of the kind a patch writes to or a template generates. Without
	// it the fields are not checked against the schema.
	Schemas *schemacheck.Loader
	// Dynamic and Mapper read the targets and dry-run the rendered objects. Without them nothing is
	// rendered and no dry-run is made. They carry the controller's own credentials, so the Validator
	// uses them only in the scope of the object being admitted and for the kinds it targets.
	Dynamic dynamic.Interface
	Mapper  apimeta.RESTMapper
	// Authorizer says what the requester of the admission (WithRequester) may read and write. The
	// dry-run reads and applies only what it allows: without it there is no dry-run.
	Authorizer RequesterAuthorizer
	// AnnotationPrefix and ManagedBy are those of the generate controller.
	AnnotationPrefix, ManagedBy string
	// DryRunTimeout is the time one admission may take in all, DefaultDryRunTimeout when zero.
	DryRunTimeout time.Duration
	// MaxDryRunTargets is how many matching targets are rendered and dry-run; 3 when zero.
	MaxDryRunTargets int
}

// Validator is the validation the admission webhook makes of the four kinds, beyond what the CRDs
// say with their own rules. It rejects what can never work, whatever the cluster holds:
//
//   - an expression that does not compile, whose result type cannot fit its field, or that cannot
//     fit the cost limit;
//   - a field the schema of the patched or generated kind does not have, and a value of the wrong
//     type, where the API server serves the schema;
//   - a namespaced AllowListGenerate that names another namespace.
//
// It only warns of what depends on the cluster, which changes after admission: the objects rendered
// against the current targets and dry-run applied are refused by the API server, or no target
// matches yet. The controller checks again at each reconcile (condition Invalid).
//
// It is safe for concurrent use.
type Validator struct {
	cfg ValidatorConfig
	// flights share the discovery of a kind among the admissions that need it.
	flights *mapperFlights
}

// NewValidator returns a Validator.
func NewValidator(cfg ValidatorConfig) *Validator {
	if cfg.DryRunTimeout <= 0 {
		cfg.DryRunTimeout = DefaultDryRunTimeout
	}
	if cfg.MaxDryRunTargets <= 0 {
		cfg.MaxDryRunTargets = 3
	}
	return &Validator{cfg: cfg, flights: &mapperFlights{inflight: map[string]*mappingCall{}}}
}

// Validate checks one object of the four kinds; src must have its namespace set when the kind is
// namespaced. The error, when the object is refused, is an Invalid status error that lists every
// problem found with its field path and the CEL or API server message. The warnings are what the
// admitted object may meet later.
func (v *Validator) Validate(ctx context.Context, src client.Object) (warnings []string, err error) {
	// One deadline for the whole admission, whatever the number of fields: the API server stops
	// waiting for the webhook after its own timeout, which the chart keeps above this one.
	ctx, cancel := context.WithTimeout(ctx, v.cfg.DryRunTimeout)
	defer cancel()
	var mapper apimeta.RESTMapper
	if v.cfg.Mapper != nil {
		mapper = newBoundedMapper(ctx, v.cfg.Mapper, v.flights) // discovery on a miss takes no context
	}
	obj, err := newObject(src, Deps{Dynamic: v.cfg.Dynamic, Mapper: mapper})
	if errors.Is(err, errNotOurKind) {
		return nil, err // an internal error, not the author's: the webhook answers it with a 500
	}
	if err != nil {
		// What is left is the targetRef.apiVersion that does not parse.
		return nil, v.invalid(src, field.ErrorList{{Type: field.ErrorTypeInvalid, Field: "spec.targetRef.apiVersion", BadValue: "", Detail: err.Error()}})
	}
	staticCtx, cancelStatic := context.WithTimeout(ctx, v.cfg.DryRunTimeout/3)
	defer cancelStatic()
	c := &admission{v: v, obj: obj, ctx: staticCtx, scopes: map[string]template.Analysis{}}
	c.checkTargeting()
	switch {
	case obj.Kind.IsPatch():
		c.checkPatch()
	default:
		c.checkGenerate()
	}
	if len(c.errs) > 0 {
		return c.warnings, v.invalid(src, c.errs)
	}
	c.dryRun(ctx)
	return c.warnings, nil
}

func (v *Validator) invalid(src client.Object, errs field.ErrorList) error {
	slices.SortStableFunc(errs, func(a, b *field.Error) int { return strings.Compare(a.Field, b.Field) })
	return apierrors.NewInvalid(schema.GroupKind{Group: ipamv1alpha1.GroupVersion.Group, Kind: string(kindOf(src))}, src.GetName(), errs)
}

// admission is the validation of one object.
type admission struct {
	v   *Validator
	obj Object
	// ctx is the context of the admission, for the reads of the static checks (the schemas).
	ctx context.Context

	errs     field.ErrorList
	warnings []string

	// access caches what the requester may do, by verb, resource and namespace.
	access map[string]bool
	// refused are the permissions already reported missing, so that a warning is one line.
	refused map[string]bool

	// scopes caches the analysis of an expression for the variables it can use.
	scopes map[string]template.Analysis

	// outGVK is the kind a generate object creates.
	outGVK schema.GroupVersionKind
	// itemScope are the variables of the expressions of a generated object.
	itemScope []string
}

// reject records a problem at a field path. With the offending value it reads "Invalid value: ...:
// detail"; without one (the value is a part of a tree) "Forbidden: detail".
func (a *admission) reject(path string, value any, format string, args ...any) {
	errType := field.ErrorTypeInvalid
	if value == nil {
		errType = field.ErrorTypeForbidden
	}
	a.errs = append(a.errs, &field.Error{Type: errType, Field: path, BadValue: value, Detail: fmt.Sprintf(format, args...)})
}

func (a *admission) warn(format string, args ...any) {
	a.warnings = append(a.warnings, fmt.Sprintf(format, args...))
}

// Variables of the expressions, by the place they are written (see the Variables table of
// docs/allowlist-patch.md).
var targetScope = []string{template.VarSelf, template.VarCIDRs}

// expect is what the result of an expression must be.
type expect int

const (
	anyResult expect = iota
	boolResult
	stringResult
	listResult
	stringOrListResult
)

// expression compiles one expression of the object, with the variables its scope declares, and
// refuses a result that cannot be what the field needs. It returns the analysis, nil on an error.
func (a *admission) expression(path, expr string, names []string, want expect) *template.Analysis {
	key := strings.Join(names, ",") + "\x00" + expr
	an, ok := a.scopes[key]
	if !ok {
		var err error
		if an, err = a.v.cfg.Engine.Analyze(expr, names...); err != nil {
			a.reject(path, expr, "%v", err)
			return nil
		}
		a.scopes[key] = an
	}
	if !fits(an.Type, want) {
		a.reject(path, expr, "evaluates to a %s, not %s", an.Type, want.String())
		return nil
	}
	return &an
}

func fits(t template.Type, want expect) bool {
	if t == template.TypeDyn || want == anyResult {
		return true
	}
	switch want {
	case boolResult:
		return t == template.TypeBool
	case stringResult:
		return t == template.TypeString
	case listResult:
		return t == template.TypeList
	case stringOrListResult:
		return t == template.TypeString || t == template.TypeList
	}
	return true
}

func (w expect) String() string {
	return map[expect]string{boolResult: "a boolean", stringResult: "a string", listResult: "a list", stringOrListResult: "a string or a list of strings"}[w]
}

// checkTargeting checks what the four kinds share: the selector, match and when.
func (a *admission) checkTargeting() {
	t := a.obj.Targeting
	if _, err := labelSelectorOf(t.TargetRef); err != nil {
		a.reject("spec.targetRef.selector", t.TargetRef.Selector, "%v", err)
	}
	if t.Match != "" {
		a.expression("spec.match", t.Match, targetScope, boolResult)
	}
	if t.When != "" {
		a.expression("spec.when", t.When, targetScope, boolResult)
	}
}

func (a *admission) checkPatch() {
	var tree map[string]any
	if err := json.Unmarshal(a.obj.Patch.Patch.Raw, &tree); err != nil || tree == nil {
		a.reject("spec.patch", string(a.obj.Patch.Patch.Raw), "must be an object")
		return
	}
	before := len(a.errs)
	a.expressions("spec.patch", tree, targetScope)
	if len(a.errs) == before { // the types of the expressions are known
		a.checkSchema("spec.patch", a.obj.Target, tree, targetScope)
	}
	a.checkUpdateMode()
}

// checkUpdateMode checks the fields of mode Update: spec.revert only goes with it, onRemoval Revert
// needs it, and it is an object of expressions that compile and fit the schema of the target, as the
// patch does.
func (a *admission) checkUpdateMode() {
	p := a.obj.Patch
	if p.Mode != "" && p.Mode != ipamv1alpha1.PatchModeApply && p.Mode != ipamv1alpha1.PatchModeUpdate {
		a.reject("spec.mode", p.Mode, "must be Apply or Update")
		return
	}
	update := p.Mode == ipamv1alpha1.PatchModeUpdate
	switch {
	case p.Revert != nil && !update:
		a.reject("spec.revert", string(p.Revert.Raw), "is only for mode Update: mode Apply gives back the fields it owns by itself")
		return
	case update && p.OnRemoval == ipamv1alpha1.OnRemovalRevert && p.Revert == nil:
		a.reject("spec.revert", nil, "is required by mode Update with onRemoval Revert: it says what to take back")
		return
	case p.Revert == nil:
		return
	}
	var tree map[string]any
	if err := json.Unmarshal(p.Revert.Raw, &tree); err != nil || tree == nil {
		a.reject("spec.revert", string(p.Revert.Raw), "must be an object")
		return
	}
	before := len(a.errs)
	a.expressions("spec.revert", tree, targetScope)
	if len(a.errs) == before {
		a.checkSchema("spec.revert", a.obj.Target, tree, targetScope)
	}
}

func (a *admission) checkGenerate() {
	g := a.obj.Generate
	if a.obj.Kind.Namespaced() && g.Namespace != "" {
		a.reject("spec.namespace", g.Namespace, "an AllowListGenerate writes only in its own namespace (%s): remove it, or use a ClusterAllowListGenerate to write in another one", a.obj.Key.Namespace)
	}
	if g.Foreach != "" && g.GroupBy != "" {
		a.reject("spec.groupBy", g.GroupBy, "foreach and groupBy are exclusive")
	}
	if g.Foreach != "" {
		a.expression("spec.foreach", g.Foreach, targetScope, listResult)
	}
	if g.GroupBy != "" {
		a.expression("spec.groupBy", g.GroupBy, targetScope, stringOrListResult)
	}
	a.itemScope = slices.Clone(targetScope)
	if g.Foreach != "" {
		a.itemScope = append(a.itemScope, template.VarItem, template.VarIndex)
	}
	if g.GroupBy != "" {
		a.itemScope = append(a.itemScope, template.VarGroup, template.VarGroupKey)
	}
	a.expression("spec.name", g.Name, a.itemScope, stringResult)
	if !a.obj.Kind.Namespaced() && g.Namespace != "" {
		a.expression("spec.namespace", g.Namespace, a.itemScope, stringResult)
	}

	var tree map[string]any
	if err := json.Unmarshal(g.Template.Raw, &tree); err != nil || tree == nil {
		a.reject("spec.template", string(g.Template.Raw), "must be an object")
		return
	}
	a.checkIdentity(tree)
	before := len(a.errs)
	a.expressions("spec.template", tree, a.itemScope)
	if len(a.errs) == before { // the types of the expressions are known
		a.checkOutput(tree)
	}
}

// checkIdentity refuses what the controller sets itself in the generated object: it names it, puts
// it in a namespace (the one of the object, or spec.namespace) and owns it.
func (a *admission) checkIdentity(tree map[string]any) {
	meta, has := tree["metadata"]
	if !has {
		return
	}
	m, ok := meta.(map[string]any)
	if !ok {
		a.reject("spec.template.metadata", meta, "must be an object")
		return
	}
	for _, f := range []string{"name", "generateName", "namespace", "ownerReferences"} {
		if _, has := m[f]; has {
			hint := "set by spec.name"
			switch f {
			case "namespace":
				hint = "set by the controller: the namespace of the object, or spec.namespace of a ClusterAllowListGenerate"
			case "ownerReferences":
				hint = "set by the controller: the target owns what it can own"
			}
			a.reject("spec.template.metadata."+f, nil, "is %s, remove it", hint)
		}
	}
}

// checkOutput finds the kind the template generates, which the controller watches, and checks the
// template against its schema.
func (a *admission) checkOutput(tree map[string]any) {
	apiVersion, kind, err := constGVK(context.Background(), a.v.cfg.Engine, tree)
	if err != nil {
		a.reject("spec.template", nil, "%v", err)
		return
	}
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		a.reject("spec.template.apiVersion", apiVersion, "%v", err)
		return
	}
	a.outGVK = gv.WithKind(kind)
	if a.obj.Kind.Namespaced() && a.obj.Deps.Mapper != nil {
		if m, err := a.obj.Deps.Mapper.RESTMapping(a.outGVK.GroupKind(), a.outGVK.Version); err == nil && m.Scope.Name() != apimeta.RESTScopeNameNamespace {
			a.reject("spec.template.kind", kind, "%s is cluster-scoped and an AllowListGenerate writes in its own namespace: use a ClusterAllowListGenerate", kind)
			return
		}
	}
	a.checkSchema("spec.template", a.outGVK, tree, a.itemScope)
}

// expressions compiles every string of a tree: each is a CEL expression.
func (a *admission) expressions(path string, tree any, names []string) {
	switch n := tree.(type) {
	case string:
		a.expression(path, n, names, anyResult)
	case map[string]any:
		for _, k := range sortedKeys(n) {
			a.expressions(path+"."+k, n[k], names)
		}
	case []any:
		for i, v := range n {
			a.expressions(fmt.Sprintf("%s[%d]", path, i), v, names)
		}
	}
}

// checkSchema compares the tree with the schema of the kind the API server serves. A kind it does
// not serve yet (a CRD installed later) or schemas it cannot read are warnings: the controller waits
// for the kind and reports it.
func (a *admission) checkSchema(path string, gvk schema.GroupVersionKind, tree map[string]any, names []string) {
	if a.v.cfg.Schemas == nil {
		return
	}
	s, err := a.v.cfg.Schemas.Schema(a.ctx, gvk)
	switch {
	case err != nil:
		a.warn("%s: the schema of %s %s could not be read (%v): its fields are not checked", path, gvk.Kind, gvk.GroupVersion(), err)
		return
	case s == nil:
		a.warn("%s: the API server serves no %s in %s (yet): its fields are not checked", path, gvk.Kind, gvk.GroupVersion())
		return
	}
	typeOf := func(expr string) template.Type {
		if an, ok := a.scopes[strings.Join(names, ",")+"\x00"+expr]; ok {
			return an.Type
		}
		return template.TypeDyn
	}
	for _, viol := range s.Check(tree, typeOf) {
		a.reject(join(path, viol.Path), nil, "%s (%s)", viol.Message, gvk.Kind)
	}
}

func join(path, sub string) string {
	if sub == "" {
		return path
	}
	if strings.HasPrefix(sub, "[") {
		return path + sub
	}
	return path + "." + sub
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
