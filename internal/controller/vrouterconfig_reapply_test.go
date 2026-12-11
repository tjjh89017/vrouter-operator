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

// Three configs share a target. The oldest, c, is Applied. a was asked to
// apply again by a younger config (Pending, ReapplyRequested,
// observedGeneration 0) and now learns that c is the active one. a has run
// on the router, so the router may hold its configuration: c must be asked
// to apply again, as it is when a is still Applied.
func TestTargetConflict_ReapplyRequestedLoserAsksActive(t *testing.T) {
	c := conflictConfig("c", 0)
	c.Status.Phase = vrouterv1.PhaseApplied
	c.Status.ObservedGeneration = 1
	a := conflictConfig("a", 1)
	a.Status.Phase = vrouterv1.PhasePending
	a.Status.Conditions = []metav1.Condition{{Type: vrouterv1.ConditionApplied, Status: metav1.ConditionFalse,
		Reason: reasonReapplyRequested, ObservedGeneration: 1, LastTransitionTime: metav1.Now()}}
	r, cl := newFakeReconciler(t, c, a)

	if done, err := r.stopOnTargetConflict(t.Context(), fetchConfig(t, cl, "a")); !done || err != nil {
		t.Fatalf("stopOnTargetConflict(a) = %v, %v; want true, nil", done, err)
	}
	if got := fetchConfig(t, cl, "c"); got.Status.ObservedGeneration != 0 {
		t.Fatalf("c not asked to apply again: observedGeneration %d, phase %q",
			got.Status.ObservedGeneration, got.Status.Phase)
	}
}

// A script that was in flight when the active config was asked to apply
// again ends with success. Its result does not show Applied=True: the router
// may get the configuration of the younger config after it, so the config
// stays Pending with reason ReapplyRequested for its current generation, and
// the next reconcile dispatches it again.
func TestRequestReapply_InFlightSuccessIsNotApplied(t *testing.T) {
	active := appliedLocalConfig()
	active.Status.Phase = vrouterv1.PhaseApplying
	active.Status.ExecPID = 4
	active.Status.Conditions[0].Status = metav1.ConditionFalse
	active.Status.Conditions[0].Reason = "Applying"
	r, cl := newFakeReconciler(t, active)
	if err := r.requestReapply(t.Context(), fetchConfig(t, cl, "c1")); err != nil {
		t.Fatalf("requestReapply: %v", err)
	}

	if _, err := r.pollExecStatus(t.Context(), fetchConfig(t, cl, "c1"), exitedOKProvider{}); err != nil {
		t.Fatalf("pollExecStatus: %v", err)
	}
	got := fetchConfig(t, cl, "c1")
	cond := meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionApplied)
	if got.Status.Phase != vrouterv1.PhasePending || got.Status.ExecPID != 0 || cond == nil ||
		cond.Status != metav1.ConditionFalse || cond.Reason != reasonReapplyRequested ||
		cond.ObservedGeneration != got.Generation {
		t.Fatalf("status %+v, want Pending with Applied=False/%s for generation %d", got.Status,
			reasonReapplyRequested, got.Generation)
	}
	if !dispatchDue(got, &vrouterv1.VRouterTarget{}) {
		t.Fatal("dispatchDue = false, want the apply that was asked for")
	}
}
