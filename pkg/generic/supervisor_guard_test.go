package generic_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"

	ipamv1alpha1 "github.com/runetes/ingress-allowlisting-controller/pkg/apis/ipam.runetes.dev/v1alpha1"
	"github.com/runetes/ingress-allowlisting-controller/pkg/generic"
)

// An object whose selector cannot be read starts nothing, so it never watches every object of the
// kind, and says why in the Invalid condition; fixing the selector starts it.
func TestInvalidSelectorStartsNothing(t *testing.T) {
	cfg := startEnv(t)
	rec := newRecorder()
	sup, c := startSupervisor(t, cfg, generic.Options{Factory: rec.factory})
	ctx := context.Background()
	newNamespace(t, c, "ns")
	obj := newObject(generic.KindAllowListPatch, "ns", "bad", "networking.k8s.io/v1", "Ingress").(*ipamv1alpha1.AllowListPatch)
	obj.Spec.TargetRef.Selector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "tier", Operator: "Contains"}}}
	require.NoError(t, c.Create(ctx, obj))

	require.Eventually(t, func() bool {
		cond := conditionOf(t, c, obj, ipamv1alpha1.ConditionInvalid)
		return cond != nil && cond.Status == metav1.ConditionTrue && cond.Reason == "InvalidSelector"
	}, waitTimeout, 20*time.Millisecond, "Invalid")
	assert.Empty(t, sup.Running())
	assert.Empty(t, sup.Informers(), "nothing is watched")
	assert.Empty(t, rec.buildsOf("AllowListPatch/ns/bad"))

	obj.Spec.TargetRef.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"tier": "edge"}}
	require.NoError(t, c.Update(ctx, obj))
	require.Eventually(t, func() bool { return len(sup.Running()) == 1 }, waitTimeout, 20*time.Millisecond, "started")
	require.Eventually(t, func() bool {
		return conditionOf(t, c, obj, ipamv1alpha1.ConditionInvalid) == nil
	}, waitTimeout, 20*time.Millisecond, "Invalid cleared")
}

// failingAccess grants everything, refuses everything when deny is set, and fails when fail is set.
type failingAccess struct{ fail, deny atomic.Bool }

func (f *failingAccess) Allowed(context.Context, authorizationv1.ResourceAttributes) (bool, error) {
	if f.fail.Load() {
		return false, errors.New("the API server is away")
	}
	return !f.deny.Load(), nil
}

// An edit that cannot be started (no permission, a selector that cannot be read, a check that
// cannot be made) stops the controller of the previous spec: it must not keep writing what the
// object no longer says. Nothing is cleaned up, since the objects it wrote stay as they are.
func TestUnstartableEditStopsThePreviousController(t *testing.T) {
	cfg := startEnv(t)
	access := &failingAccess{}
	rec := newRecorder()
	sup, c := startSupervisor(t, cfg, generic.Options{Factory: rec.factory, Access: access, RBACRetry: 100 * time.Millisecond})
	ctx := context.Background()
	newNamespace(t, c, "ns")
	obj := newObject(generic.KindAllowListPatch, "ns", "edited", "networking.k8s.io/v1", "Ingress").(*ipamv1alpha1.AllowListPatch)
	require.NoError(t, c.Create(ctx, obj))
	require.Eventually(t, func() bool { return len(sup.Running()) == 1 }, waitTimeout, 20*time.Millisecond, "started")

	edit := func(change func(*ipamv1alpha1.AllowListPatch)) {
		// The Supervisor writes the conditions of the object, so a read can be stale by the update.
		require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := c.Get(ctx, keyOf(obj), obj); err != nil {
				return err
			}
			change(obj)
			return c.Update(ctx, obj)
		}))
	}
	stopped := func(what string) {
		require.Eventually(t, func() bool { return len(sup.Running()) == 0 }, waitTimeout, 20*time.Millisecond, what)
		assert.Empty(t, sup.Informers(), "nothing watches for it any more")
		assert.Zero(t, rec.cleanups("AllowListPatch/ns/edited"), "its writes are not undone")
	}
	started := func(what string) {
		require.Eventually(t, func() bool { return len(sup.Running()) == 1 }, waitTimeout, 20*time.Millisecond, what)
	}

	access.deny.Store(true)
	edit(func(o *ipamv1alpha1.AllowListPatch) { o.Spec.Patch.Raw = []byte(`{"metadata":{"labels":{"x":"'z'"}}}`) })
	stopped("permissions lost")
	access.deny.Store(false)
	started("permissions back")

	edit(func(o *ipamv1alpha1.AllowListPatch) {
		o.Spec.TargetRef.Selector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "t", Operator: "Contains"}}}
	})
	stopped("invalid selector")
	edit(func(o *ipamv1alpha1.AllowListPatch) { o.Spec.TargetRef.Selector = nil })
	started("selector fixed")

	access.fail.Store(true)
	edit(func(o *ipamv1alpha1.AllowListPatch) { o.Spec.Patch.Raw = []byte(`{"metadata":{"labels":{"x":"'w'"}}}`) })
	stopped("check failing")
}

// A controller that cannot be stopped still gets its reason on the object: the condition is set
// first, so the object never shows the state of the previous spec while the old controller may run.
// The stop fails here because the controller was already removed from the dcr manager behind the
// Supervisor's back.
func TestConditionIsSetEvenWhenTheOldControllerCannotBeStopped(t *testing.T) {
	cases := map[string]struct {
		edit func(*ipamv1alpha1.AllowListPatch)
		deny bool
		fail bool
		cond string
		want func(*metav1.Condition) bool
	}{
		"permissions lost": {
			deny: true, cond: ipamv1alpha1.ConditionRBACMissing,
			want: func(c *metav1.Condition) bool {
				return c.Status == metav1.ConditionTrue && c.Reason == "PermissionDenied"
			},
		},
		"check failing": {
			fail: true, cond: ipamv1alpha1.ConditionRBACMissing,
			want: func(c *metav1.Condition) bool {
				return c.Status == metav1.ConditionUnknown && c.Reason == "CheckFailed"
			},
		},
		"invalid selector": {
			edit: func(o *ipamv1alpha1.AllowListPatch) {
				o.Spec.TargetRef.Selector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "t", Operator: "Contains"}}}
			},
			cond: ipamv1alpha1.ConditionInvalid,
			want: func(c *metav1.Condition) bool {
				return c.Status == metav1.ConditionTrue && c.Reason == "InvalidSelector"
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := startEnv(t)
			access := &failingAccess{}
			sup, c := startSupervisor(t, cfg, generic.Options{Factory: newRecorder().factory, Access: access, RBACRetry: 100 * time.Millisecond})
			ctx := context.Background()
			newNamespace(t, c, "ns")
			obj := newObject(generic.KindAllowListPatch, "ns", "stuck", "networking.k8s.io/v1", "Ingress").(*ipamv1alpha1.AllowListPatch)
			require.NoError(t, c.Create(ctx, obj))
			require.Eventually(t, func() bool { return len(sup.Running()) == 1 }, waitTimeout, 20*time.Millisecond, "started")
			require.NoError(t, sup.Manager().RemoveController(sup.Running()[0].Controller))
			access.deny.Store(tc.deny)
			access.fail.Store(tc.fail)

			require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
				if err := c.Get(ctx, keyOf(obj), obj); err != nil {
					return err
				}
				obj.Spec.Patch.Raw = []byte(`{"metadata":{"labels":{"x":"'z'"}}}`)
				if tc.edit != nil {
					tc.edit(obj)
				}
				return c.Update(ctx, obj)
			}))

			require.Eventually(t, func() bool {
				cond := conditionOf(t, c, obj, tc.cond)
				return cond != nil && tc.want(cond)
			}, waitTimeout, 20*time.Millisecond, "the condition of the refusal")
		})
	}
}

// A permission check that cannot be made is no refusal and no consent: the object says so
// (RBACMissing Unknown), starts nothing, and is asked again at the RBAC interval.
func TestAccessCheckFailureIsReportedAndRetried(t *testing.T) {
	cfg := startEnv(t)
	access := &failingAccess{}
	access.fail.Store(true)
	sup, c := startSupervisor(t, cfg, generic.Options{Factory: newRecorder().factory, Access: access, RBACRetry: 100 * time.Millisecond})
	ctx := context.Background()
	newNamespace(t, c, "ns")
	obj := newObject(generic.KindAllowListPatch, "ns", "unchecked", "networking.k8s.io/v1", "Ingress")
	require.NoError(t, c.Create(ctx, obj))

	require.Eventually(t, func() bool {
		cond := conditionOf(t, c, obj, ipamv1alpha1.ConditionRBACMissing)
		return cond != nil && cond.Status == metav1.ConditionUnknown
	}, waitTimeout, 20*time.Millisecond, "RBACMissing Unknown")
	assert.Empty(t, sup.Running())

	access.fail.Store(false)
	require.Eventually(t, func() bool { return len(sup.Running()) == 1 }, waitTimeout, 20*time.Millisecond, "started at the next check")
	require.Eventually(t, func() bool {
		return conditionOf(t, c, obj, ipamv1alpha1.ConditionRBACMissing) == nil
	}, waitTimeout, 20*time.Millisecond, "RBACMissing cleared")
}
