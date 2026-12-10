/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

var bindingKey = client.ObjectKey{Namespace: "default", Name: "b"}

func readBinding(t *testing.T, c client.Reader) *vrouterv1.VRouterBinding {
	t.Helper()
	var b vrouterv1.VRouterBinding
	if err := c.Get(t.Context(), bindingKey, &b); err != nil {
		t.Fatal(err)
	}
	return &b
}

// writeFixture builds the rollout fixture with the finalizer already on
// the binding, so that the first Reconcile runs the walk.
func writeFixture(t *testing.T, targets []string, rollout *vrouterv1.RolloutSpec) (client.WithWatch, *VRouterBindingReconciler) {
	t.Helper()
	objs := make([]client.Object, 0, len(targets)+2)
	objs = append(objs, rolloutTemplate("cfg"))
	for _, name := range targets {
		objs = append(objs, rolloutTarget(name))
	}
	b := rolloutBinding(targets, rollout)
	b.Finalizers = []string{vrouterv1.FinalizerName}
	objs = append(objs, b)
	cl, scheme := newRolloutFixture(t, objs...)
	api, ok := cl.(client.WithWatch)
	if !ok {
		t.Fatalf("%T is not a client.WithWatch", cl)
	}
	return api, &VRouterBindingReconciler{Client: api, Scheme: scheme}
}

// The walk stamps the frontier, then writes the config of that target. A
// reconcile right after can read the new config together with a binding
// copy from before the stamp. It must not take the old frontier as current
// and write the next target's config in the same interval.
func TestBindingRollout_StaleFrontierDoesNotWriteNextTarget(t *testing.T) {
	api, r := writeFixture(t, []string{"t0", "t1"}, &vrouterv1.RolloutSpec{
		Mode:         vrouterv1.RolloutModeFixedInterval,
		WaitInterval: metav1.Duration{Duration: time.Hour},
	})
	cache := &staleCache{}
	cache.freeze(t, api, &vrouterv1.VRouterBinding{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "default"}})

	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: bindingKey}); err != nil {
		t.Fatal(err)
	}
	if _, ok := getConfig(t, api, "t0"); !ok {
		t.Fatal("the first reconcile did not write the config of t0")
	}

	stale := &VRouterBindingReconciler{Client: cache.client(api), Scheme: r.Scheme}
	_, err := stale.Reconcile(t.Context(), ctrl.Request{NamespacedName: bindingKey})
	if _, ok := getConfig(t, api, "t1"); ok {
		t.Fatal("a reconcile on a binding copy from before the frontier stamp wrote the config of t1 " +
			"one interval early")
	}
	if !apierrors.IsConflict(err) {
		t.Fatalf("reconcile on the stale binding copy returned %v, want a conflict", err)
	}
	if f := readBinding(t, api).Status.Rollout; f == nil || f.LastUpdatedTarget != "t0" {
		t.Fatalf("frontier = %+v, want t0", f)
	}
}

// A status write decided from a binding copy that misses a newer status
// write is rejected and does not replace the newer status.
func TestBindingStatus_StaleCopyDoesNotOverwriteNewerStatus(t *testing.T) {
	api, r := writeFixture(t, []string{"t0"}, nil)
	cache := &staleCache{}
	cache.freeze(t, api, &vrouterv1.VRouterBinding{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "default"}})

	newer := readBinding(t, api)
	meta.SetStatusCondition(&newer.Status.Conditions, metav1.Condition{
		Type: vrouterv1.ConditionReady, Status: metav1.ConditionFalse, Reason: "ReconcileError", Message: "newer",
	})
	if err := api.Status().Update(t.Context(), newer); err != nil {
		t.Fatal(err)
	}

	stale := &VRouterBindingReconciler{Client: cache.client(api), Scheme: r.Scheme}
	_, err := stale.Reconcile(t.Context(), ctrl.Request{NamespacedName: bindingKey})
	if !apierrors.IsConflict(err) {
		t.Fatalf("reconcile on a stale binding copy returned %v, want a conflict", err)
	}
	cond := meta.FindStatusCondition(readBinding(t, api).Status.Conditions, vrouterv1.ConditionReady)
	if cond == nil || cond.Message != "newer" {
		t.Fatalf("Ready = %+v, want the newer status kept", cond)
	}
}

// countStatusWrites returns a client that counts the status writes of
// VRouterBindings.
func countStatusWrites(api client.WithWatch, n *atomic.Int32) client.Client {
	return interceptor.NewClient(api, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if _, ok := obj.(*vrouterv1.VRouterBinding); ok {
				n.Add(1)
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if _, ok := obj.(*vrouterv1.VRouterBinding); ok {
				n.Add(1)
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
}

// While a WaitForApplied rollout is halted, or waits for every config to
// be Applied, each poll finds the same Ready condition. A poll that
// changes nothing must not write the status.
func TestBindingRollout_PollWithoutChangeWritesNoStatus(t *testing.T) {
	rollout := &vrouterv1.RolloutSpec{
		Mode:         vrouterv1.RolloutModeWaitForApplied,
		PollInterval: metav1.Duration{Duration: 10 * time.Second},
	}
	req := ctrl.Request{NamespacedName: bindingKey}

	t.Run("halted on a Failed config", func(t *testing.T) {
		api, r := writeFixture(t, []string{"t0", "t1"}, rollout)
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		markConfigFailed(t, api, "t0")
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if c := readyCondition(readBinding(t, api)); c == nil || c.Reason != ReasonRolloutHalted {
			t.Fatalf("Ready = %+v, want RolloutHalted", c)
		}

		var writes atomic.Int32
		poll := &VRouterBindingReconciler{Client: countStatusWrites(api, &writes), Scheme: r.Scheme}
		if _, err := poll.Reconcile(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if n := writes.Load(); n != 0 {
			t.Fatalf("status writes in a poll that changes nothing = %d, want 0", n)
		}
	})

	t.Run("waiting for every config Applied", func(t *testing.T) {
		api, r := writeFixture(t, []string{"t0", "t1"}, rollout)
		for _, name := range []string{"t0", "t1"} {
			if _, err := r.Reconcile(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			markConfigApplied(t, api, name, time.Now().Add(-time.Minute))
		}
		markConfigAppliedForGeneration(t, api, "t0", 2, 1, time.Now().Add(-time.Minute))
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if c := readyCondition(readBinding(t, api)); c == nil || c.Message != "waiting for all configs Applied" {
			t.Fatalf("Ready = %+v, want the wait for all configs Applied", c)
		}

		var writes atomic.Int32
		poll := &VRouterBindingReconciler{Client: countStatusWrites(api, &writes), Scheme: r.Scheme}
		if _, err := poll.Reconcile(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if n := writes.Load(); n != 0 {
			t.Fatalf("status writes in a poll that changes nothing = %d, want 0", n)
		}
	})
}
