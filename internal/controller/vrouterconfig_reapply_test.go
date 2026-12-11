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
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// An Applied active config that must apply again drops Applied=True in the
// same write that asks for the apply, so `kubectl wait
// --for=condition=Applied` does not pass on a config that waits for a new
// apply.
func TestRequestReapply_DropsApplied(t *testing.T) {
	active := appliedLocalConfig()
	r, cl := newFakeReconciler(t, active)

	if err := r.requestReapply(t.Context(), fetchConfig(t, cl, "c1")); err != nil {
		t.Fatalf("requestReapply: %v", err)
	}
	got := fetchConfig(t, cl, "c1")
	cond := meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionApplied)
	if got.Status.ObservedGeneration != 0 {
		t.Fatalf("observedGeneration = %d, want 0", got.Status.ObservedGeneration)
	}
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != reasonReapplyRequested ||
		cond.ObservedGeneration != got.Generation {
		t.Fatalf("Applied = %+v, want False/%s for generation %d", cond, reasonReapplyRequested, got.Generation)
	}
	if got.Status.Phase != vrouterv1.PhasePending || got.Status.Message != cond.Message {
		t.Fatalf("phase = %q, message = %q; want Pending and the condition message", got.Status.Phase, got.Status.Message)
	}
	if !dispatchDue(got, localKubeVirtTarget()) {
		t.Fatal("the config does not dispatch after the request")
	}
}

// A script in flight keeps its phase and its Applying report: its result
// is recorded first, and the reset observedGeneration dispatches again after
// it.
func TestRequestReapply_KeepsExecInFlight(t *testing.T) {
	active := appliedLocalConfig()
	active.Status.Phase = vrouterv1.PhaseApplying
	active.Status.ExecPID = 4
	active.Status.Conditions[0].Status = metav1.ConditionFalse
	active.Status.Conditions[0].Reason = "Applying"
	r, cl := newFakeReconciler(t, active)

	if err := r.requestReapply(t.Context(), fetchConfig(t, cl, "c1")); err != nil {
		t.Fatalf("requestReapply: %v", err)
	}
	got := fetchConfig(t, cl, "c1")
	cond := meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionApplied)
	if got.Status.ObservedGeneration != 0 || got.Status.Phase != vrouterv1.PhaseApplying || got.Status.ExecPID != 4 ||
		cond.Reason != "Applying" {
		t.Fatalf("observedGeneration=%d phase=%q execPID=%d Applied reason=%q; want 0, Applying, 4, Applying",
			got.Status.ObservedGeneration, got.Status.Phase, got.Status.ExecPID, cond.Reason)
	}
}
