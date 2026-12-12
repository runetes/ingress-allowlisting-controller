package generic

import (
	"context"
	"encoding/json"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
)

// statusManager is the field manager under which the patch and generate controllers own the
// status they fill: counts, tracked objects and the conditions Ready, Conflict, Invalid and
// StatusTruncated. The Supervisor owns LegacyWriterActive and KindNotFound under its own manager,
// so neither removes the other's conditions.
const statusManager = "allowlist-patch-controller"

// controllerConditions are the condition types the patch and generate controllers own.
var controllerConditions = []string{
	ipamv1alpha1.ConditionReady,
	ipamv1alpha1.ConditionConflict,
	ipamv1alpha1.ConditionInvalid,
	ipamv1alpha1.ConditionStatusTruncated,
}

// writeStatus applies status (anything that marshals to the status object) to the status
// subresource of src, server-side, under statusManager.
func writeStatus(ctx context.Context, c client.Client, src client.Object, status any) error {
	raw, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("marshal the status: %w", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return fmt.Errorf("marshal the status: %w", err)
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": ipamv1alpha1.GroupVersion.String(),
		"kind":       string(kindOf(src)),
		"metadata":   map[string]any{"name": src.GetName()},
		"status":     fields,
	}}
	if ns := src.GetNamespace(); ns != "" {
		_ = unstructured.SetNestedField(u.Object, ns, "metadata", "namespace")
	}
	err = c.SubResource("status").Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(statusManager), client.ForceOwnership)
	if err != nil {
		return client.IgnoreNotFound(fmt.Errorf("write the status of %s %s: %w", kindOf(src), client.ObjectKeyFromObject(src), err))
	}
	return nil
}

// condition builds one condition, keeping the transition time of the previous one when the status
// did not change, so a reconcile that decides the same writes the same status.
func condition(previous []metav1.Condition, now metav1.Time, generation int64, typ string, status metav1.ConditionStatus, reason, message string) metav1.Condition {
	c := metav1.Condition{Type: typ, Status: status, Reason: reason, Message: message, ObservedGeneration: generation, LastTransitionTime: now}
	for _, p := range previous {
		if p.Type == typ && p.Status == status {
			c.LastTransitionTime = p.LastTransitionTime
		}
	}
	return c
}

// sameDecision compares conditions by what the controller decides: type, status, reason, message
// and the generation they are about.
func sameDecision(a, b []metav1.Condition) bool {
	if len(a) != len(b) {
		return false
	}
	for _, x := range a {
		found := false
		for _, y := range b {
			if x.Type == y.Type {
				found = x.Status == y.Status && x.Reason == y.Reason && x.Message == y.Message && x.ObservedGeneration == y.ObservedGeneration
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// ownConditions keeps the conditions of conds the controllers own.
func ownConditions(conds []metav1.Condition) []metav1.Condition {
	var out []metav1.Condition
	for _, c := range conds {
		for _, t := range controllerConditions {
			if c.Type == t {
				out = append(out, c)
			}
		}
	}
	return out
}
