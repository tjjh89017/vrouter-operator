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
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// bindingOwner is a controller owner reference to a VRouterBinding.
func bindingOwner(name string, uid types.UID) []metav1.OwnerReference {
	return []metav1.OwnerReference{{
		APIVersion: vrouterv1.GroupVersion.String(), Kind: "VRouterBinding", Name: name,
		UID: uid, Controller: new(true), BlockOwnerDeletion: new(true),
	}}
}

// Mode WaitForApplied: the write gate keeps only the time gate when the
// frontier config is controlled by another object; it neither takes that
// config's Applied condition as its own nor waits for it.
func TestBindingRollout_GateTimeOnlyForFrontierNotControlled(t *testing.T) {
	binding := ownedBinding([]string{"t0", "t1"}, &vrouterv1.RolloutSpec{
		Mode:             vrouterv1.RolloutModeWaitForApplied,
		PollInterval:     metav1.Duration{Duration: 10 * time.Second},
		WaitAfterApplied: metav1.Duration{Duration: time.Minute},
	})
	binding.Status.Rollout = &vrouterv1.RolloutStatus{
		LastUpdatedTarget: "t1",
		LastUpdateTime:    metav1.NewTime(time.Now().Add(-time.Second)),
	}
	cl, scheme := newRolloutFixture(t, rolloutTemplate("cfg"), rolloutTarget("t0"), rolloutTarget("t1"), binding)
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
	createObject(t, cl, configOf("b.t1", "t1", nil, desiredSpec(t, r, binding, "t1")))
	markConfigApplied(t, cl, "t1", time.Now().Add(-time.Hour))

	res, err := r.onChange(t.Context(), reconcile.Request{}, binding)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if res.RequeueAfter <= 50*time.Second || res.RequeueAfter > time.Minute {
		t.Errorf("result = %+v, want the rest of waitAfterApplied from the frontier stamp", res)
	}
	if _, ok := getConfig(t, cl, "t0"); ok {
		t.Error("config b.t0 was written on the Applied condition of a config that the binding does not control")
	}
}

// Mode WaitForApplied: the frontier is t1, its config is missing or another
// object controls it, and a new render changes the earlier target t0. The
// walk never reaches t1, so waiting for its Applied condition would wait for
// ever; the time gate lets t0 be written.
func TestBindingRollout_FrontierConfigGoneDoesNotLockEarlierTarget(t *testing.T) {
	for _, frontierCfg := range []string{"missing", "not controlled"} {
		t.Run(frontierCfg, func(t *testing.T) {
			binding := ownedBinding([]string{"t0", "t1"}, &vrouterv1.RolloutSpec{
				Mode:         vrouterv1.RolloutModeWaitForApplied,
				PollInterval: metav1.Duration{Duration: 10 * time.Second},
			})
			binding.Status.Rollout = &vrouterv1.RolloutStatus{
				LastUpdatedTarget: "t1", LastUpdateTime: metav1.NewTime(time.Now().Add(-time.Hour)),
			}
			cl, scheme := newRolloutFixture(t, rolloutTemplate("cfg"), rolloutTarget("t0"), rolloutTarget("t1"), binding)
			r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
			createObject(t, cl, configOf("b.t0", "t0", bindingOwner("b", ownedBindingUID), handMadeSpec("t0")))
			if frontierCfg == "not controlled" {
				createObject(t, cl, configOf("b.t1", "t1", nil, desiredSpec(t, r, binding, "t1")))
			}

			if _, err := r.onChange(t.Context(), reconcile.Request{}, binding); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if cfg, _ := getConfig(t, cl, "t0"); cfg.Spec.Config == "hand-made" {
				t.Fatal("config b.t0 was not written: the walk waits for a frontier config that it never writes")
			}
			if f := binding.Status.Rollout; f == nil || f.LastUpdatedTarget != "t0" {
				t.Errorf("frontier = %+v, want t0", f)
			}
		})
	}
}

// Mode WaitForApplied: a frontier config that the binding controls still
// gates an earlier target until it is Applied.
func TestBindingRollout_GateStillWaitsForControlledFrontier(t *testing.T) {
	binding := ownedBinding([]string{"t0", "t1"}, &vrouterv1.RolloutSpec{
		Mode:         vrouterv1.RolloutModeWaitForApplied,
		PollInterval: metav1.Duration{Duration: 10 * time.Second},
	})
	binding.Status.Rollout = &vrouterv1.RolloutStatus{
		LastUpdatedTarget: "t1", LastUpdateTime: metav1.NewTime(time.Now().Add(-time.Hour)),
	}
	cl, scheme := newRolloutFixture(t, rolloutTemplate("cfg"), rolloutTarget("t0"), rolloutTarget("t1"), binding)
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
	createObject(t, cl, configOf("b.t0", "t0", bindingOwner("b", ownedBindingUID), handMadeSpec("t0")))
	createObject(t, cl, configOf("b.t1", "t1", bindingOwner("b", ownedBindingUID), desiredSpec(t, r, binding, "t1")))

	res, err := r.onChange(t.Context(), reconcile.Request{}, binding)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if res.RequeueAfter != 10*time.Second {
		t.Errorf("result = %+v, want a poll after 10s", res)
	}
	if cfg, _ := getConfig(t, cl, "t0"); cfg.Spec.Config != "hand-made" {
		t.Error("config b.t0 was written before the frontier config b.t1 was Applied")
	}
}
