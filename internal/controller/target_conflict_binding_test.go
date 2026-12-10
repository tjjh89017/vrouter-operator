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
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// bindingConflictFixture returns a fake client with target t0, template tmpl
// and the given objects.
func bindingConflictFixture(t *testing.T, objs ...client.Object) (client.Client, *runtime.Scheme) {
	t.Helper()
	return newRolloutFixture(t, append(objs, rolloutTarget("t0"), rolloutTemplate("cfg"))...)
}

func namedBinding(name string, rollout *vrouterv1.RolloutSpec) *vrouterv1.VRouterBinding {
	b := rolloutBinding([]string{"t0"}, rollout)
	b.Name = name
	return b
}

func TestBinding_ReportsTargetConflictAndItsEnd(t *testing.T) {
	first, second := namedBinding("a", nil), namedBinding("b", nil)
	cl, scheme := bindingConflictFixture(t, first, second)
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
	ctx := context.Background()

	for _, b := range []*vrouterv1.VRouterBinding{first, second, first} {
		if _, err := r.onChange(ctx, reconcile.Request{}, b); err != nil {
			t.Fatalf("reconcile %s: %v", b.Name, err)
		}
	}
	if cond := readyCondition(first); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("binding a: Ready = %+v, want True", cond)
	}
	cond := readyCondition(second)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != vrouterv1.ReasonTargetConflict {
		t.Fatalf("binding b: Ready = %+v, want False/%s", cond, vrouterv1.ReasonTargetConflict)
	}
	if !strings.Contains(cond.Message, `"b.t0"`) || !strings.Contains(cond.Message, "default/a.t0") {
		t.Fatalf("binding b: Ready message = %q, want it to name b.t0 and default/a.t0", cond.Message)
	}

	var active vrouterv1.VRouterConfig
	if err := cl.Get(ctx, client.ObjectKey{Namespace: "default", Name: "a.t0"}, &active); err != nil {
		t.Fatal(err)
	}
	reqs := r.bindingsOnSameTarget(ctx, &active)
	if len(reqs) != 2 {
		t.Fatalf("an event of config a.t0 queues %v, want bindings a and b", reqs)
	}
	if err := cl.Delete(ctx, &active); err != nil {
		t.Fatal(err)
	}
	if _, err := r.onChange(ctx, reconcile.Request{}, second); err != nil {
		t.Fatalf("reconcile b after the delete: %v", err)
	}
	if cond := readyCondition(second); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("binding b after the delete: Ready = %+v, want True", cond)
	}
}

func TestOnChange_WaitForApplied_HaltsOnTargetConflict(t *testing.T) {
	pollInterval := 10 * time.Second
	rollout := &vrouterv1.RolloutSpec{
		Mode:         vrouterv1.RolloutModeWaitForApplied,
		PollInterval: metav1.Duration{Duration: pollInterval},
	}
	binding := rolloutBinding([]string{"t0", "t1"}, rollout)
	// A config of another owner on t0 that sorts before b.t0.
	other := &vrouterv1.VRouterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "a.t0", Namespace: "default"},
		Spec:       vrouterv1.VRouterConfigSpec{TargetRef: vrouterv1.NameRef{Name: "t0"}},
	}
	cl, scheme := newRolloutFixture(t, rolloutTarget("t0"), rolloutTarget("t1"), rolloutTemplate("cfg"), binding, other)
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
	ctx := context.Background()

	if _, err := r.onChange(ctx, reconcile.Request{}, binding); err != nil {
		t.Fatalf("reconcile 1: %v", err)
	}
	if _, ok := getConfig(t, cl, "t0"); !ok {
		t.Fatal("reconcile 1: the walk did not write b.t0")
	}

	result, err := r.onChange(ctx, reconcile.Request{}, binding)
	if err != nil {
		t.Fatalf("reconcile 2: %v", err)
	}
	if result.RequeueAfter != pollInterval {
		t.Errorf("reconcile 2: RequeueAfter = %v, want %v", result.RequeueAfter, pollInterval)
	}
	if _, ok := getConfig(t, cl, "t1"); ok {
		t.Error("reconcile 2: the walk wrote b.t1 past a target in conflict")
	}
	cond := readyCondition(binding)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != ReasonRolloutHalted {
		t.Fatalf("reconcile 2: Ready = %+v, want False/%s", cond, ReasonRolloutHalted)
	}
	if !strings.Contains(cond.Message, `"b.t0"`) || !strings.Contains(cond.Message, "default/a.t0") {
		t.Fatalf("reconcile 2: Ready message = %q, want it to name b.t0 and default/a.t0", cond.Message)
	}
}

func TestOnChange_FixedInterval_ReportsTargetConflictAtTheEnd(t *testing.T) {
	binding := rolloutBinding([]string{"t0"}, &vrouterv1.RolloutSpec{
		Mode:         vrouterv1.RolloutModeFixedInterval,
		WaitInterval: metav1.Duration{Duration: time.Minute},
	})
	other := &vrouterv1.VRouterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "a.t0", Namespace: "default"},
		Spec:       vrouterv1.VRouterConfigSpec{TargetRef: vrouterv1.NameRef{Name: "t0"}},
	}
	cl, scheme := newRolloutFixture(t, rolloutTarget("t0"), rolloutTemplate("cfg"), binding, other)
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
	ctx := context.Background()

	if _, err := r.onChange(ctx, reconcile.Request{}, binding); err != nil {
		t.Fatalf("reconcile 1: %v", err)
	}
	backdateFrontier(t, cl, binding, 2*time.Minute)
	if _, err := r.onChange(ctx, reconcile.Request{}, binding); err != nil {
		t.Fatalf("reconcile 2: %v", err)
	}
	if cond := readyCondition(binding); cond == nil || cond.Reason != vrouterv1.ReasonTargetConflict {
		t.Fatalf("Ready = %+v, want False/%s", cond, vrouterv1.ReasonTargetConflict)
	}
}
