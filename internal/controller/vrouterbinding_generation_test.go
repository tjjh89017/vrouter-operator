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
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// setConfigGeneration sets metadata.generation of "b.<target>" and keeps its
// status. The fake client does not raise the generation on a spec change
// as the API server does.
func setConfigGeneration(t *testing.T, cl client.Client, target string, generation int64) {
	t.Helper()
	cfg, ok := getConfig(t, cl, target)
	if !ok {
		t.Fatalf("b.%s does not exist", target)
	}
	cfg.Generation = generation
	if err := cl.Update(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
}

// WaitForApplied. t0 is Failed for generation 1. A new render rewrites its
// spec (generation 2). Until the config controller dispatches generation 2,
// the phase is still the Failed of generation 1. The walk must wait and show
// RolloutInProgress, not halt on the old result. Once generation 2 fails
// too, it halts.
func TestRollout_WaitForApplied_FailedOfPreviousGenerationDoesNotHalt(t *testing.T) {
	api, r := writeFixture(t, []string{"t0", "t1"}, &vrouterv1.RolloutSpec{
		Mode:         vrouterv1.RolloutModeWaitForApplied,
		PollInterval: metav1.Duration{Duration: 10 * time.Second},
	})
	req := ctrl.Request{NamespacedName: bindingKey}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	setConfigGeneration(t, api, "t0", 1)
	markConfigFailed(t, api, "t0")
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if c := readyCondition(readBinding(t, api)); c == nil || c.Reason != ReasonRolloutHalted {
		t.Fatalf("Ready = %+v, want %s on the Failed config of the current generation", c, ReasonRolloutHalted)
	}

	var tmpl vrouterv1.VRouterTemplate
	if err := api.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "tmpl"}, &tmpl); err != nil {
		t.Fatal(err)
	}
	tmpl.Spec.Config = "cfg2"
	if err := api.Update(t.Context(), &tmpl); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if cfg, _ := getConfig(t, api, "t0"); cfg.Spec.Config != "cfg2" {
		t.Fatalf("the new render did not rewrite t0: %q", cfg.Spec.Config)
	}
	setConfigGeneration(t, api, "t0", 2)

	res, err := r.Reconcile(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	c := readyCondition(readBinding(t, api))
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonRolloutInProgress {
		t.Fatalf("Ready = %+v, want False/%s while generation 2 is not dispatched", c, ReasonRolloutInProgress)
	}
	if res.RequeueAfter != 10*time.Second {
		t.Errorf("RequeueAfter = %v, want the poll interval", res.RequeueAfter)
	}
	if _, ok := getConfig(t, api, "t1"); ok {
		t.Fatal("t1 written while t0 is not Applied")
	}

	markConfigFailed(t, api, "t0")
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if c := readyCondition(readBinding(t, api)); c == nil || c.Reason != ReasonRolloutHalted {
		t.Fatalf("Ready = %+v, want %s once generation 2 is Failed", c, ReasonRolloutHalted)
	}
}

// The mirror case: an Applied condition of the previous generation does not
// complete the rollout. Ready stays False until every config is Applied for
// its current generation.
func TestRollout_WaitForApplied_AppliedOfPreviousGenerationDoesNotComplete(t *testing.T) {
	api, r := writeFixture(t, []string{"t0", "t1"}, &vrouterv1.RolloutSpec{
		Mode:         vrouterv1.RolloutModeWaitForApplied,
		PollInterval: metav1.Duration{Duration: 10 * time.Second},
	})
	req := ctrl.Request{NamespacedName: bindingKey}
	past := time.Now().Add(-time.Minute)
	for _, name := range []string{"t0", "t1"} {
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		markConfigApplied(t, api, name, past)
	}
	// t0 got a spec change out of the walk's sight: generation 3, Applied
	// still for generation 2.
	markConfigAppliedForGeneration(t, api, "t0", 3, 2, past)
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if c := readyCondition(readBinding(t, api)); c == nil || c.Status != metav1.ConditionFalse {
		t.Fatalf("Ready = %+v, want False while t0 is Applied only for an older generation", c)
	}

	markConfigAppliedForGeneration(t, api, "t0", 3, 3, past)
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if c := readyCondition(readBinding(t, api)); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("Ready = %+v, want True once every config is Applied for its generation", c)
	}
}
