package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The four kinds of this file let a user patch or create objects of any kind from the CIDRs the
// controller resolves, without a hard-coded writer:
//
//   - AllowListPatch / ClusterAllowListPatch change fields of objects that exist;
//   - AllowListGenerate / ClusterAllowListGenerate create objects, one or several per target.
//
// The namespaced kinds act only in their own namespace. The Cluster kinds act on targets of every
// namespace and, for Generate, may create objects in another namespace than the target's.
//
// Every string below named "CEL" or documented as an expression is a CEL expression evaluated by
// the template engine (see docs/allowlist-patch.md). Variables are named for what they are: .self
// is the target object, .cidrs the CIDRs object the target references, .item and .index the
// element of foreach, .group the members of a groupBy group and .groupKey its key.

// OnRemoval says what happens to the fields a patch wrote when the patch object is deleted or its
// target stops matching.
// +kubebuilder:validation:Enum=Retain;Revert
type OnRemoval string

const (
	// OnRemovalRetain keeps the written fields: an allowlist that vanishes with its source would
	// open the target to everyone, so this is the fail-closed default.
	OnRemovalRetain OnRemoval = "Retain"
	// OnRemovalRevert removes the fields the controller owns (server-side apply ownership).
	OnRemovalRevert OnRemoval = "Revert"
)

// PatchMode is how a patch object writes its targets.
// +kubebuilder:validation:Enum=Apply;Update
type PatchMode string

const (
	// PatchModeApply writes with server-side apply, under the field manager of the object, without
	// forcing: a field another manager owns is a conflict. Revert gives back the fields the object
	// owns. It fits maps and scalars; it cannot change an atomic list another manager wrote.
	PatchModeApply PatchMode = "Apply"
	// PatchModeUpdate reads the target, merges the rendered patch into it (as a JSON merge patch
	// does: maps by key, a null removes a key, lists and scalars are replaced) and writes it back
	// with the resourceVersion it read, again on a conflict. It fits what apply cannot own, such as
	// the atomic spec.rules of an HTTPRoute, and gives it back with spec.revert.
	PatchModeUpdate PatchMode = "Update"
)

// TargetRef says which objects a patch or generate object acts on.
type TargetRef struct {
	// APIVersion of the targets, e.g. networking.k8s.io/v1. It cannot change once set: the objects
	// already patched or generated are tracked under it.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self.matches('^([a-z0-9]([-a-z0-9.]*[a-z0-9])?/)?[A-Za-z0-9]+$')",message="apiVersion must be [group/]version, e.g. networking.k8s.io/v1"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="targetRef.apiVersion is immutable"
	APIVersion string `json:"apiVersion"`
	// Kind of the targets, e.g. Ingress. It cannot change once set, like apiVersion.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self.matches('^[A-Z][A-Za-z0-9]*$')",message="kind must be CamelCase without a group, e.g. Ingress"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="targetRef.kind is immutable"
	Kind string `json:"kind"`
	// Selector keeps the targets whose labels it matches. It is sent to the API server, so it
	// narrows what the controller watches. Without it every object of the kind is a candidate.
	// +kubebuilder:validation:Optional
	Selector *metav1.LabelSelector `json:"selector,omitempty"`
}

// AllowListTargeting is what the four kinds share to choose the objects they act on.
type AllowListTargeting struct {
	// TargetRef is the kind of the objects to act on, and a label selector over them.
	TargetRef TargetRef `json:"targetRef"`
	// Match is a CEL expression over .self (the target) and .cidrs (the CIDRs objects of the
	// cluster) that is true for the targets to act on. It covers what labels cannot: annotations,
	// spec fields and the CIDRs a target references. Without it every target the selector keeps
	// matches.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	Match string `json:"match,omitempty"`
	// When is a CEL expression over .self, .cidrs and lookup(...) that is true while the action
	// applies to a matching target, e.g. .self.spec.type == "LoadBalancer". A matching target for
	// which it is false is left alone (a patch is left as it is, generated objects are deleted).
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	When string `json:"when,omitempty"`
}

// AllowListPatchSpec defines the desired state of AllowListPatch.
// +kubebuilder:validation:XValidation:rule="!has(self.revert) || (has(self.mode) && self.mode == 'Update')",message="revert is only for mode Update: mode Apply gives back the fields it owns by itself"
// +kubebuilder:validation:XValidation:rule="!(has(self.mode) && self.mode == 'Update' && has(self.onRemoval) && self.onRemoval == 'Revert') || has(self.revert)",message="mode Update with onRemoval Revert needs spec.revert: it says what to take back"
type AllowListPatchSpec struct {
	AllowListTargeting `json:",inline"`

	// Patch holds the fields to set on each target, in the shape of the target. Every string is a
	// CEL expression: a field that evaluates to a list or a map is written as one. In mode Apply the
	// patch is applied server-side under the field manager allowlist-patch/<namespace>.<name>; in
	// mode Update it is merged into the target (see Mode), and is rendered again from the target
	// each time, so an expression that adds to a list must leave it as it is once it is there.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	Patch apiextensionsv1.JSON `json:"patch"`

	// Mode is how the targets are written: Apply (default) is server-side apply, Update is a read,
	// merge and write with the resourceVersion that was read, retried on a conflict. Use Update for
	// what apply cannot own and give back, such as an element of the atomic spec.rules of an
	// HTTPRoute that its author owns as a whole. Update does not know who else wrote a field: the
	// resourceVersion only keeps it from overwriting a change made since it read the target.
	// It cannot change: what one mode wrote is taken back by that mode (the fields the field manager
	// owns, or spec.revert), so a patch object of the other mode is a new object.
	// +kubebuilder:default=Apply
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="mode cannot change: delete the object and create it again"
	Mode PatchMode `json:"mode,omitempty"`

	// Revert, in mode Update, says what to take back when the patch is withdrawn (onRemoval:
	// Revert and the object is deleted, or the target stops matching or `when` is false): a tree of
	// the shape of the target, rendered from the target as it is then (.self), and merged into it
	// like patch. It removes what the patch added and nothing else, e.g. the filters of the rules
	// that are the patch's own; a null removes a key. Required for mode Update with onRemoval Revert.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Type=object
	// +kubebuilder:pruning:PreserveUnknownFields
	Revert *apiextensionsv1.JSON `json:"revert,omitempty"`

	// OnRemoval says what happens to the written fields when this object is deleted or its target
	// stops matching: Retain keeps them, Revert removes the fields this object owns (mode Apply) or
	// renders spec.revert and writes it (mode Update).
	// +kubebuilder:default=Retain
	// +kubebuilder:validation:Optional
	OnRemoval OnRemoval `json:"onRemoval,omitempty"`
}

// AllowListGenerateSpec defines the desired state of AllowListGenerate.
// +kubebuilder:validation:XValidation:rule="!(has(self.foreach) && has(self.groupBy))",message="foreach and groupBy are exclusive: use foreach for one object per item, groupBy for one per group"
type AllowListGenerateSpec struct {
	AllowListGenerateCommon `json:",inline"`

	// Namespace is not supported: an AllowListGenerate writes only in its own namespace (a
	// ClusterAllowListGenerate writes in another one). The field exists so that a value is reported
	// as Invalid by the controller, with nothing written, instead of being dropped without a word.
	// +kubebuilder:validation:Optional
	Namespace string `json:"namespace,omitempty"`
}

// ClusterAllowListGenerateSpec defines the desired state of ClusterAllowListGenerate.
// +kubebuilder:validation:XValidation:rule="!(has(self.foreach) && has(self.groupBy))",message="foreach and groupBy are exclusive: use foreach for one object per item, groupBy for one per group"
type ClusterAllowListGenerateSpec struct {
	AllowListGenerateCommon `json:",inline"`

	// Namespace is a CEL expression for the namespace of each generated object, e.g. the namespace
	// of the Gateway a route attaches to. Without it the object is created in the target's
	// namespace (or is cluster-scoped, when its kind is). A generated object in another namespace
	// than its target cannot be owned by it and is found again through its labels.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	Namespace string `json:"namespace,omitempty"`
}

// AllowListGenerateCommon is the part of a generate spec both scopes have.
type AllowListGenerateCommon struct {
	AllowListTargeting `json:",inline"`

	// Foreach is a CEL expression over .self evaluating to a list: one object is generated per
	// item, with .item and .index available to the other expressions. Without it one object is
	// generated per target. It excludes groupBy.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	Foreach string `json:"foreach,omitempty"`

	// GroupBy is a CEL expression over .self evaluating to a string, or to a list of strings for a
	// target that belongs to several groups: the targets of the same non-empty value are generated
	// together, one object per group, with .group the list of its members (ordered by namespace
	// and name) and .groupKey the value. A target whose value is empty is generated alone: .group
	// holds only it and .groupKey is empty. A name that evaluates to an empty string means no
	// object for that group. It excludes foreach.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	GroupBy string `json:"groupBy,omitempty"`

	// Name is a CEL expression for the name of each generated object. It must differ between the
	// items of a foreach and the groups of a groupBy.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Template is the object to generate: apiVersion, kind, and any other field, where every string
	// is a CEL expression. The controller adds the name, the namespace, the ownership labels and,
	// when the target can own it, the ownerReference to the target.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	Template apiextensionsv1.JSON `json:"template"`
}

// MaxTrackedObjects caps status.patched and status.generated (the maxItems of both lists), so a
// selector matching thousands of objects cannot push the object past the etcd size limit (about
// 1.5 MiB; an entry is about 400 bytes, so the cap keeps the lists near 200 KiB). When there are
// more objects, the extra ones are not listed individually, matchedTargets and outputs keep
// counting them, and the StatusTruncated condition is true. Cleanup and Revert of the unlisted
// objects find them again through their ownership labels or the field manager.
const MaxTrackedObjects = 500

// Condition types of AllowListStatus.Conditions.
const (
	ConditionReady              = "Ready"
	ConditionKindNotFound       = "KindNotFound"
	ConditionRBACMissing        = "RBACMissing"
	ConditionLegacyWriterActive = "LegacyWriterActive"
	ConditionConflict           = "Conflict"
	// ConditionInvalid is true while a CEL expression or a rendered object is rejected; the
	// message carries the CEL or API server error.
	ConditionInvalid = "Invalid"
	// ConditionStatusTruncated is true while more than MaxTrackedObjects objects are patched or
	// generated and the lists of the status hold only the first MaxTrackedObjects.
	ConditionStatusTruncated = "StatusTruncated"
)

// TrackedObjectState is what the controller last did to an object it patched or generated.
type TrackedObjectState string

const (
	// TrackedObjectApplied: the rendered output is written.
	TrackedObjectApplied TrackedObjectState = "Applied"
	// TrackedObjectConflict: the write was refused, another manager owns the fields or the
	// object exists without our labels. Nothing was changed.
	TrackedObjectConflict TrackedObjectState = "Conflict"
	// TrackedObjectReverted: the fields were removed by onRemoval: Revert. Patch kinds only.
	TrackedObjectReverted TrackedObjectState = "Reverted"
)

// TrackedObject identifies an object a patch or generate object wrote, and what was written.
// Cleanup and Revert read these lists, so a restart removes exactly what was recorded.
type TrackedObject struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	APIVersion string `json:"apiVersion"`
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Kind string `json:"kind"`
	// Namespace is empty for a cluster-scoped object.
	// +kubebuilder:validation:Optional
	Namespace string `json:"namespace,omitempty"`
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// UID tells the object apart from a later one of the same name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	UID string `json:"uid"`
	// ObservedGeneration is the metadata.generation of the object after the last write, when the
	// kind has one.
	// +kubebuilder:validation:Optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// ResourceVersion of the object after the last write.
	// +kubebuilder:validation:Optional
	ResourceVersion string `json:"resourceVersion,omitempty"`
	// LastApplied is when the controller last wrote the object; it changes only when a write
	// happened, never when a reconcile found nothing to do.
	// +kubebuilder:validation:Optional
	LastApplied *metav1.Time `json:"lastApplied,omitempty"`
	// Hash identifies the rendered output last written. The output is canonical (sorted, de-duplicated
	// CIDRs, stable order), so an unchanged hash means nothing is written.
	// +kubebuilder:validation:Optional
	Hash string `json:"hash,omitempty"`
}

// PatchedObject is a target an AllowListPatch or ClusterAllowListPatch wrote to.
type PatchedObject struct {
	TrackedObject `json:",inline"`
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=Applied;Conflict;Reverted
	State TrackedObjectState `json:"state"`
}

// GeneratedObject is an object an AllowListGenerate or ClusterAllowListGenerate created.
type GeneratedObject struct {
	TrackedObject `json:",inline"`
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=Applied;Conflict
	State TrackedObjectState `json:"state"`
	// Source is the target it was generated for (kind/namespace/name), followed by #<key> of the
	// foreach item when there is one. Empty for the object of a group, which has no single target.
	// +kubebuilder:validation:Optional
	Source string `json:"source,omitempty"`
	// Group is the groupBy value of the group it renders, empty without groupBy and for a target
	// generated alone.
	// +kubebuilder:validation:Optional
	Group string `json:"group,omitempty"`
}

// AllowListPatchStatus defines the observed state of AllowListPatch and ClusterAllowListPatch.
type AllowListPatchStatus struct {
	AllowListStatus `json:",inline"`

	// Patched lists the objects patched, up to MaxTrackedObjects (500); see StatusTruncated.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=500
	Patched []PatchedObject `json:"patched,omitempty"`
}

// AllowListGenerateStatus defines the observed state of AllowListGenerate and
// ClusterAllowListGenerate.
type AllowListGenerateStatus struct {
	AllowListStatus `json:",inline"`

	// Generated lists the objects created, up to MaxTrackedObjects (500); see StatusTruncated.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=500
	Generated []GeneratedObject `json:"generated,omitempty"`
}

// AllowListStatus is what the observed state of the four kinds shares.
type AllowListStatus struct {
	// ObservedGeneration is the generation of the spec the conditions are about.
	// +kubebuilder:validation:Optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// MatchedTargets is how many objects the last reconcile found matching.
	// +kubebuilder:validation:Optional
	MatchedTargets int32 `json:"matchedTargets,omitempty"`

	// Outputs is how many objects the controller owns because of this object: the patched targets
	// for a patch kind, the generated objects for a generate kind.
	// +kubebuilder:validation:Optional
	Outputs int32 `json:"outputs,omitempty"`

	// Conditions: Ready, KindNotFound, RBACMissing, LegacyWriterActive, Conflict, Invalid and
	// StatusTruncated.
	// +kubebuilder:validation:Optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Kind",type=string,JSONPath=`.spec.targetRef.kind`
// +kubebuilder:printcolumn:name="Matched",type=integer,JSONPath=`.status.matchedTargets`
// +kubebuilder:printcolumn:name="Outputs",type=integer,JSONPath=`.status.outputs`

// AllowListPatch sets fields of existing objects of one kind, in its own namespace, from CIDRs.
type AllowListPatch struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AllowListPatchSpec   `json:"spec"`
	Status AllowListPatchStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Kind",type=string,JSONPath=`.spec.targetRef.kind`
// +kubebuilder:printcolumn:name="Matched",type=integer,JSONPath=`.status.matchedTargets`
// +kubebuilder:printcolumn:name="Outputs",type=integer,JSONPath=`.status.outputs`

// ClusterAllowListPatch sets fields of existing objects of one kind, in every namespace, from CIDRs.
type ClusterAllowListPatch struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AllowListPatchSpec   `json:"spec"`
	Status AllowListPatchStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Kind",type=string,JSONPath=`.spec.targetRef.kind`
// +kubebuilder:printcolumn:name="Matched",type=integer,JSONPath=`.status.matchedTargets`
// +kubebuilder:printcolumn:name="Outputs",type=integer,JSONPath=`.status.outputs`

// AllowListGenerate creates objects, in its own namespace, for each matching target of one kind.
type AllowListGenerate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AllowListGenerateSpec   `json:"spec"`
	Status AllowListGenerateStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Kind",type=string,JSONPath=`.spec.targetRef.kind`
// +kubebuilder:printcolumn:name="Matched",type=integer,JSONPath=`.status.matchedTargets`
// +kubebuilder:printcolumn:name="Outputs",type=integer,JSONPath=`.status.outputs`

// ClusterAllowListGenerate creates objects, in any namespace, for each matching target of one kind.
type ClusterAllowListGenerate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ClusterAllowListGenerateSpec `json:"spec"`
	Status AllowListGenerateStatus      `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AllowListPatchList contains a list of AllowListPatch.
type AllowListPatchList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AllowListPatch `json:"items"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster

// ClusterAllowListPatchList contains a list of ClusterAllowListPatch.
type ClusterAllowListPatchList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ClusterAllowListPatch `json:"items"`
}

// +kubebuilder:object:root=true

// AllowListGenerateList contains a list of AllowListGenerate.
type AllowListGenerateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AllowListGenerate `json:"items"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster

// ClusterAllowListGenerateList contains a list of ClusterAllowListGenerate.
type ClusterAllowListGenerateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ClusterAllowListGenerate `json:"items"`
}
