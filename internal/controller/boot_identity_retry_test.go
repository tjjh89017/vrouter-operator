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
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// bootRetryFixture holds config c1 of the remote target r1 in one API, a
// config reconciler on a simulated clock, and a target reconciler.
type bootRetryFixture struct {
	api    client.Client
	clock  *simClock
	cfgs   *VRouterConfigReconciler
	target *VRouterTargetReconciler
}

// newBootRetryFixture stores cfg and target. cfg's last dispatch stamped
// dispatched, dispatchedAgo before the start of the clock, and cfg holds its
// next dispatch for the retry interval from the start of the clock, as after
// a busy result.
func newBootRetryFixture(t *testing.T, phase string, dispatchedAgo time.Duration,
	target *vrouterv1.VRouterTarget) *bootRetryFixture {
	t.Helper()
	clock := newSimClock()
	dispatched := metav1.NewTime(clock.Now().Add(-dispatchedAgo))
	cfg := appliedConfig(&dispatched)
	cfg.Status.Phase = phase
	cfg.Finalizers = []string{vrouterv1.FinalizerName}

	scheme := runtime.NewScheme()
	if err := vrouterv1.AddToScheme(scheme); err != nil {
		t.Fatalf("register scheme: %v", err)
	}
	api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cfg, target).
		WithStatusSubresource(&vrouterv1.VRouterConfig{}, &vrouterv1.VRouterTarget{}).Build()
	f := &bootRetryFixture{
		api:    api,
		clock:  clock,
		cfgs:   &VRouterConfigReconciler{Client: api, Scheme: scheme, Now: clock.Now},
		target: &VRouterTargetReconciler{Client: api, Scheme: scheme},
	}
	f.cfgs.retryAfter(fetchConfig(t, api, "c1"), applyRetryInterval)
	return f
}

// reconcile runs one Reconcile of c1.
func (f *bootRetryFixture) reconcile(t *testing.T) (ctrl.Result, error) {
	t.Helper()
	return f.cfgs.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "c1"}})
}

// expectGated checks that a Reconcile of c1 ends at the retry gate: it asks
// for a requeue and writes nothing, so no stamp changes.
func (f *bootRetryFixture) expectGated(t *testing.T) {
	t.Helper()
	before := fetchConfig(t, f.api, "c1")
	res, err := f.reconcile(t)
	if err != nil || res.RequeueAfter <= 0 {
		t.Fatalf("Reconcile = %+v, %v; want a requeue at the end of the retry interval", res, err)
	}
	after := fetchConfig(t, f.api, "c1")
	if after.ResourceVersion != before.ResourceVersion {
		t.Fatalf("a Reconcile held by the retry interval wrote the config: %+v", after.Status)
	}
}

// dispatchAll runs the dispatch step for c1, as onChange does once the gate
// lets it pass, until nothing is left to do. It returns the dispatches.
func (f *bootRetryFixture) dispatchAll(t *testing.T, target *vrouterv1.VRouterTarget) int {
	t.Helper()
	prov := &countingOKProvider{}
	for range 4 {
		if wait := f.cfgs.dispatchWait(fetchConfig(t, f.api, "c1")); wait > 0 {
			t.Fatalf("dispatch step reached while the retry gate still holds c1 for %v", wait)
		}
		res, err := f.cfgs.dispatchOrPoll(t.Context(), fetchConfig(t, f.api, "c1"), prov, target)
		if err != nil {
			t.Fatalf("dispatchOrPoll: %v", err)
		}
		if res.RequeueAfter == 0 {
			break
		}
	}
	return prov.execCount
}

// expectStampAt checks that the last dispatch of c1 stamped at, the time of
// the simulated clock when it ran.
func (f *bootRetryFixture) expectStampAt(t *testing.T, at time.Time) {
	t.Helper()
	got := fetchConfig(t, f.api, "c1").Status.LastRebootHandledTime
	if got == nil || !got.Time.Equal(at.Truncate(time.Second)) {
		t.Fatalf("lastRebootHandledTime = %v, want the dispatch time %v", got, at)
	}
}

// should not dispatch a config that waits in a retry hold early when the
// remote target reboots, and should dispatch it once when the hold ends.
func TestBootChange_HeldConfigWaitsForRetryInterval(t *testing.T) {
	start := newSimClock().Now()
	reboot := metav1.NewTime(start.Add(-2 * time.Second))
	target := remoteTarget(vrouterv1.VRouterTargetStatus{VMRunning: true, BootID: bootB, LastRebootTime: &reboot})
	f := newBootRetryFixture(t, vrouterv1.PhasePending, 5*time.Second, target)

	f.clock.step(time.Second)
	f.expectGated(t)

	f.clock.advanceTo(start.Add(applyRetryInterval))
	if n := f.dispatchAll(t, target); n != 1 {
		t.Fatalf("after the hold: dispatches = %d, want 1", n)
	}
	f.expectStampAt(t, f.clock.Now())
	if n := f.dispatchAll(t, target); n != 0 {
		t.Fatalf("same boot again: dispatches = %d, want 0", n)
	}
}

// should not let an old retry hold block the forced re-apply of an Applied
// config after a reboot of the remote target.
func TestBootChange_AppliedConfigIgnoresOldHold(t *testing.T) {
	start := newSimClock().Now()
	reboot := metav1.NewTime(start.Add(-2 * time.Second))
	target := remoteTarget(vrouterv1.VRouterTargetStatus{VMRunning: true, BootID: bootB, LastRebootTime: &reboot})
	f := newBootRetryFixture(t, vrouterv1.PhaseApplied, 5*time.Second, target)

	f.clock.step(time.Second)
	// The gate lets the reconcile pass. It then stops at the provider build,
	// because the test has no client for a remote cluster.
	if _, err := f.reconcile(t); err == nil || !strings.Contains(err.Error(), "build provider") {
		t.Fatalf("Reconcile error = %v, want it to pass the retry gate and stop at the provider build", err)
	}
	if n := f.dispatchAll(t, target); n != 1 {
		t.Fatalf("forced re-apply: dispatches = %d, want 1", n)
	}
	f.expectStampAt(t, f.clock.Now())
}

// should keep the dispatch stamp when the retry gate ends reconciles early,
// so the first boot ID still finds the dispatch before the reboot, and the
// config applies once when the hold ends.
func TestBootFirstID_GatedReconcilesKeepStamp(t *testing.T) {
	start := newSimClock().Now()
	target := remoteTarget(vrouterv1.VRouterTargetStatus{VMRunning: true})
	f := newBootRetryFixture(t, vrouterv1.PhasePending, 5*time.Second, target)
	dispatched := fetchConfig(t, f.api, "c1").Status.LastRebootHandledTime.DeepCopy()

	f.clock.step(time.Second)
	for range 3 {
		f.expectGated(t)
	}
	if got := fetchConfig(t, f.api, "c1").Status.LastRebootHandledTime; !got.Equal(dispatched) {
		t.Fatalf("lastRebootHandledTime = %v after gated reconciles, want %v", got, dispatched)
	}

	boot := start.Add(-2 * time.Second)
	polled := pollOnce(t, f.target, f.api, &fakeBootProvider{running: true, reads: []bootRead{{id: bootA, bootTime: boot}}})
	if polled.Status.LastRebootTime == nil || !polled.Status.LastRebootTime.Time.Equal(boot) {
		t.Fatalf("lastRebootTime = %v, want the boot after the dispatch %v", polled.Status.LastRebootTime, boot)
	}

	f.clock.advanceTo(start.Add(applyRetryInterval))
	if n := f.dispatchAll(t, polled); n != 1 {
		t.Fatalf("after the hold: dispatches = %d, want 1", n)
	}
	f.expectStampAt(t, f.clock.Now())
	if n := f.dispatchAll(t, polled); n != 0 {
		t.Fatalf("same boot again: dispatches = %d, want 0", n)
	}
}
