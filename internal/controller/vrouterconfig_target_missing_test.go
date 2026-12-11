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
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// expectNotApplicable checks the report of a config that the controller does
// not act on: phase Pending, no exec, no ApplyDeferred, and Applied=False
// with reason and a message that contains text, also in status.message.
func expectNotApplicable(t *testing.T, cfg *vrouterv1.VRouterConfig, reason, text string) {
	t.Helper()
	cond := meta.FindStatusCondition(cfg.Status.Conditions, vrouterv1.ConditionApplied)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != reason ||
		cond.ObservedGeneration != cfg.Generation {
		t.Fatalf("Applied = %+v, want False/%s for generation %d", cond, reason, cfg.Generation)
	}
	if !strings.Contains(cond.Message, text) || cfg.Status.Message != cond.Message {
		t.Fatalf("message = %q, condition message = %q; want both to contain %q", cfg.Status.Message, cond.Message, text)
	}
	if cfg.Status.Phase != vrouterv1.PhasePending || cfg.Status.ExecPID != 0 || cfg.Status.ExecStartedTime != nil {
		t.Fatalf("phase = %q, execPID = %d, execStartedTime = %v; want Pending and no exec",
			cfg.Status.Phase, cfg.Status.ExecPID, cfg.Status.ExecStartedTime)
	}
	if d := meta.FindStatusCondition(cfg.Status.Conditions, vrouterv1.ConditionApplyDeferred); d != nil {
		t.Fatalf("ApplyDeferred = %+v, want none", d)
	}
}

// expectQuiet reconciles name once more and checks that it returns no error,
// no requeue and writes nothing: the report is written once, and the config
// does not loop.
func expectQuiet(t *testing.T, r *VRouterConfigReconciler, cl client.Client, name string) {
	t.Helper()
	before := fetchConfig(t, cl, name).ResourceVersion
	res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: name}})
	if err != nil || res.RequeueAfter != 0 {
		t.Fatalf("reconcile = %+v, %v; want no requeue and no error", res, err)
	}
	if after := fetchConfig(t, cl, name).ResourceVersion; after != before {
		t.Fatalf("reconcile wrote the config again: resourceVersion %s -> %s", before, after)
	}
}

// A config whose target does not exist reports it, returns no error (so no
// "Reconciler error" line and no backoff loop), and starts by itself when
// the target is created: the create event of the target maps to it.
func TestOnChange_TargetNotFound(t *testing.T) {
	r, cl := newLocalKubeVirtReconciler(t, appliedLocalConfig())
	req := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "c1"}}

	res, err := r.Reconcile(t.Context(), req)
	if err != nil || res.RequeueAfter != 0 {
		t.Fatalf("reconcile = %+v, %v; want no requeue and no error", res, err)
	}
	expectNotApplicable(t, fetchConfig(t, cl, "c1"), reasonTargetNotFound, "VRouterTarget default/r1")
	expectQuiet(t, r, cl, "c1")

	target := localKubeVirtTarget()
	if err := cl.Create(t.Context(), target); err != nil {
		t.Fatal(err)
	}
	if got := requestNames(r.configsForTarget(t.Context(), target)); len(got) != 1 || got[0] != "c1" {
		t.Fatalf("the create event of the target queues %v, want [c1]", got)
	}
	// The target exists, and its VM does not run yet: the report is removed,
	// and the Pending phase dispatches once the VM runs.
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatalf("reconcile after the create: %v", err)
	}
	got := fetchConfig(t, cl, "c1")
	if cond := meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionApplied); cond != nil ||
		got.Status.Message != "" || got.Status.Phase != vrouterv1.PhasePending {
		t.Fatalf("after the create: phase %q, message %q, Applied %+v; want Pending with no report",
			got.Status.Phase, got.Status.Message, cond)
	}
}

// A config that waits for an endpoint that does not answer loses that report
// when its target is deleted: the outage no longer concerns it.
func TestOnChange_TargetNotFound_ReplacesEndpointReport(t *testing.T) {
	cfg := appliedLocalConfig()
	cfg.Status.Phase = vrouterv1.PhasePending
	cfg.Status.Message = "endpoint https://pve:8006 has not answered since 2026-12-01T00:00:00Z"
	cfg.Status.Conditions = []metav1.Condition{
		{Type: vrouterv1.ConditionApplyDeferred, Status: metav1.ConditionTrue, Reason: reasonEndpointUnreachable,
			Message: cfg.Status.Message, ObservedGeneration: 1, LastTransitionTime: metav1.Now()},
		{Type: vrouterv1.ConditionApplied, Status: metav1.ConditionFalse, Reason: reasonEndpointUnreachable,
			Message: cfg.Status.Message, ObservedGeneration: 1, LastTransitionTime: metav1.Now()},
	}
	r, cl := newLocalKubeVirtReconciler(t, cfg)

	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cfg)}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	expectNotApplicable(t, fetchConfig(t, cl, "c1"), reasonTargetNotFound, "VRouterTarget default/r1")
}

// An exec in flight on a target that is gone is dropped: no provider can
// reach it, and a target created again starts with a fresh dispatch.
func TestOnChange_TargetNotFound_DropsExec(t *testing.T) {
	cfg := appliedLocalConfig()
	started := metav1.Now()
	cfg.Status.Phase = vrouterv1.PhaseApplying
	cfg.Status.ExecPID = 12
	cfg.Status.ExecStartedTime = &started
	r, cl := newLocalKubeVirtReconciler(t, cfg)

	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cfg)}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	expectNotApplicable(t, fetchConfig(t, cl, "c1"), reasonTargetNotFound, "VRouterTarget default/r1")
}

// A config whose target cannot be used (missing, or a reference to another
// namespace) waits for an outside change, not for a timer: it has no apply
// to retry. A retry hold left from an earlier busy or daemon result must not
// delay the dispatch once the cause is gone, and must not stay in memory.
func TestWaitsForNoRetry_TargetReports(t *testing.T) {
	for _, reason := range []string{reasonTargetNotFound, vrouterv1.ReasonUnresolvedReference, vrouterv1.ReasonTargetConflict} {
		cfg := appliedLocalConfig()
		cfg.Status.Phase = vrouterv1.PhasePending
		cfg.Status.Conditions[0].Status = metav1.ConditionFalse
		cfg.Status.Conditions[0].Reason = reason
		r, _ := newFakeReconciler(t, cfg)
		r.dispatchHolds.hold(client.ObjectKeyFromObject(cfg), cfg.Generation, time.Now().Add(time.Hour))
		if !waitsForNoRetry(cfg) || r.dispatchWait(cfg) != 0 {
			t.Fatalf("%s: waitsForNoRetry = %v, dispatchWait = %v; want true and no wait",
				reason, waitsForNoRetry(cfg), r.dispatchWait(cfg))
		}
	}
}

// The reconcile that records a reference to another namespace removes the
// retry hold of the config.
func TestReconcile_RefusedConfigReleasesHold(t *testing.T) {
	cfg := appliedLocalConfig()
	cfg.Spec.TargetRef.Namespace = "other"
	r, _ := newLocalKubeVirtReconciler(t, cfg)
	key := client.ObjectKeyFromObject(cfg)
	now := time.Now()
	r.dispatchHolds.hold(key, cfg.Generation, now.Add(time.Hour))

	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if left := r.dispatchHolds.remaining(key, cfg.Generation, now); left != 0 {
		t.Fatalf("hold left after the refusal: %s", left)
	}
}
