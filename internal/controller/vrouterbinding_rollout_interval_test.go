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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// With the webhooks off, pollInterval can be 0s or negative. The walk must
// still wait for the frontier to be Applied, and poll at the default.
func TestRollout_WaitForApplied_NonPositivePollIntervalKeepsTheGate(t *testing.T) {
	for _, poll := range []time.Duration{0, -5 * time.Second} {
		t.Run(poll.String(), func(t *testing.T) {
			api, r := writeFixture(t, []string{"t0", "t1"}, &vrouterv1.RolloutSpec{
				Mode:         vrouterv1.RolloutModeWaitForApplied,
				PollInterval: metav1.Duration{Duration: poll},
			})
			clock := newTestClock()
			r.Now = clock.Now
			req := ctrl.Request{NamespacedName: bindingKey}

			res, err := r.Reconcile(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if res.RequeueAfter != defaultPollInterval {
				t.Errorf("RequeueAfter after the write = %v, want %v", res.RequeueAfter, defaultPollInterval)
			}

			clock.advance(time.Hour)
			res, err = r.Reconcile(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := getConfig(t, api, "t1"); ok {
				t.Fatal("t1 written while t0 is not Applied")
			}
			if res.RequeueAfter != defaultPollInterval {
				t.Errorf("RequeueAfter while t0 is not Applied = %v, want %v", res.RequeueAfter, defaultPollInterval)
			}

			markConfigApplied(t, api, "t0", clock.Now())
			if _, err := r.Reconcile(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if _, ok := getConfig(t, api, "t1"); !ok {
				t.Fatal("t1 not written after t0 is Applied")
			}
		})
	}
}

// A FixedInterval rollout without a positive waitInterval has no gate. It
// writes nothing and says why.
func TestRollout_FixedInterval_NonPositiveWaitIntervalWritesNothing(t *testing.T) {
	for _, wait := range []time.Duration{0, -time.Minute} {
		t.Run(wait.String(), func(t *testing.T) {
			api, r := writeFixture(t, []string{"t0", "t1"}, &vrouterv1.RolloutSpec{
				Mode:         vrouterv1.RolloutModeFixedInterval,
				WaitInterval: metav1.Duration{Duration: wait},
			})
			clock := newTestClock()
			r.Now = clock.Now
			for range 3 {
				res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: bindingKey})
				if err != nil {
					t.Fatal(err)
				}
				if res.RequeueAfter != 0 {
					t.Errorf("RequeueAfter = %v, want none: a change of the binding queues it", res.RequeueAfter)
				}
				clock.advance(time.Hour)
			}
			if cfgs := listBindingConfigs(t, api); len(cfgs) != 0 {
				t.Fatalf("%d VRouterConfigs written, want none", len(cfgs))
			}
			c := readyCondition(readBinding(t, api))
			if c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonRolloutHalted ||
				!strings.Contains(c.Message, "waitInterval is "+wait.String()) {
				t.Fatalf("Ready = %+v, want False/%s naming waitInterval %s", c, ReasonRolloutHalted, wait)
			}
		})
	}
}

// A waitInterval set to 0s in the middle of a rollout stops the walk.
func TestRollout_FixedInterval_ZeroWaitIntervalMidRolloutStops(t *testing.T) {
	api, r := writeFixture(t, []string{"t0", "t1"}, &vrouterv1.RolloutSpec{
		Mode:         vrouterv1.RolloutModeFixedInterval,
		WaitInterval: metav1.Duration{Duration: time.Hour},
	})
	clock := newTestClock()
	r.Now = clock.Now
	req := ctrl.Request{NamespacedName: bindingKey}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if _, ok := getConfig(t, api, "t0"); !ok {
		t.Fatal("t0 not written")
	}

	b := readBinding(t, api)
	b.Spec.Rollout.WaitInterval = metav1.Duration{}
	if err := api.Update(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	clock.advance(2 * time.Hour)
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if _, ok := getConfig(t, api, "t1"); ok {
		t.Fatal("t1 written with waitInterval 0s")
	}
	if c := readyCondition(readBinding(t, api)); c == nil || c.Reason != ReasonRolloutHalted {
		t.Fatalf("Ready = %+v, want reason %s", c, ReasonRolloutHalted)
	}
}

// A negative waitAfterApplied acts as 0s: no soak, but the walk still waits
// for the frontier to be Applied.
func TestRollout_WaitForApplied_NegativeWaitAfterAppliedStillWaitsForApplied(t *testing.T) {
	api, r := writeFixture(t, []string{"t0", "t1"}, &vrouterv1.RolloutSpec{
		Mode:             vrouterv1.RolloutModeWaitForApplied,
		PollInterval:     metav1.Duration{Duration: 10 * time.Second},
		WaitAfterApplied: metav1.Duration{Duration: -time.Hour},
	})
	clock := newTestClock()
	r.Now = clock.Now
	req := ctrl.Request{NamespacedName: bindingKey}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	clock.advance(time.Hour)
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if _, ok := getConfig(t, api, "t1"); ok {
		t.Fatal("t1 written while t0 is not Applied")
	}
	markConfigApplied(t, api, "t0", clock.Now())
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if _, ok := getConfig(t, api, "t1"); !ok {
		t.Fatal("t1 not written after t0 is Applied")
	}
}
