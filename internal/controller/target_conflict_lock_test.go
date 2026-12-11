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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// These tests run the conflict rule against guestLockProvider, which models
// the guest lock of the apply script: a run that starts while another run
// holds the lock exits busy and loads nothing.

// reconcileOnLock runs the steps of onChange for the named config with prov
// in place of a provider built from the target: the conflict check, the
// removal of an old conflict report, then readiness, poll and dispatch.
func reconcileOnLock(t *testing.T, r *VRouterConfigReconciler, api client.Client, name string, prov *guestLockProvider) error {
	t.Helper()
	cfg := fetchConfig(t, api, name)
	if done, err := r.stopOnTargetConflict(t.Context(), cfg); done || err != nil {
		return err
	}
	read := cfg.DeepCopy()
	removeTargetReport(cfg)
	result, err := r.checkReadyAndDispatch(t.Context(), cfg, prov, &vrouterv1.VRouterTarget{})
	_, err = r.writeReportRemoval(t.Context(), read, cfg, result, err)
	return err
}

func mustReconcileOnLock(t *testing.T, r *VRouterConfigReconciler, api client.Client, name string, prov *guestLockProvider) {
	t.Helper()
	if err := reconcileOnLock(t, r, api, name, prov); err != nil {
		t.Fatalf("reconcile %s: %v", name, err)
	}
	if got := fetchConfig(t, api, name); got.Status.Phase == vrouterv1.PhaseFailed {
		t.Fatalf("%s is Failed (%s), want never Failed", name, got.Status.Message)
	}
}

func execCount(p *guestLockProvider) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.nextPID
}

// Two configs are created in the same second. The name makes "a" the active
// one, but "b" reaches the cache first and dispatches. Once "b" sees "a", it
// stops. "a" finds the router busy with the run of "b", retries, and loads
// after that run ends, so the router ends with the configuration of "a".
func TestTargetConflict_TieLoserDispatchesFirst_ActiveLoadsLast(t *testing.T) {
	api, _ := newConflictFixture(t, conflictConfig("a", 0), conflictConfig("b", 0))
	prov := newGuestLockProvider()
	cfgA, cfgB := fetchConfig(t, api, "a").Spec.Config, fetchConfig(t, api, "b").Spec.Config

	early := &VRouterConfigReconciler{Client: &cacheWithoutConfig{Client: api, hidden: "a"}, Scheme: api.Scheme()}
	mustReconcileOnLock(t, early, api, "b", prov)
	if prov.loadsOf(cfgB) != 1 {
		t.Fatalf("b loaded %d times before it saw a, want 1", prov.loadsOf(cfgB))
	}

	r := &VRouterConfigReconciler{Client: api, Scheme: api.Scheme()}
	mustReconcileOnLock(t, r, api, "b", prov)
	gotB := fetchConfig(t, api, "b")
	expectTargetConflict(t, gotB, "a")

	// The run of b still holds the lock: a is dispatched, finds it busy and
	// stays Pending.
	mustReconcileOnLock(t, r, api, "a", prov)
	mustReconcileOnLock(t, r, api, "a", prov)
	gotA := fetchConfig(t, api, "a")
	if busy := meta.FindStatusCondition(gotA.Status.Conditions, vrouterv1.ConditionApplyDeferred); busy == nil {
		t.Fatalf("a while b runs: phase %q, message %q; want ApplyDeferred", gotA.Status.Phase, gotA.Status.Message)
	}
	if prov.loadsOf(cfgA) != 0 {
		t.Fatal("a loaded while the run of b held the router")
	}

	prov.finish() // the run of b ends
	mustReconcileOnLock(t, r, api, "a", prov)
	prov.finish() // the run of a ends
	mustReconcileOnLock(t, r, api, "a", prov)
	gotA = fetchConfig(t, api, "a")
	if gotA.Status.Phase != vrouterv1.PhaseApplied || prov.loadsOf(cfgA) != 1 {
		t.Fatalf("a: phase %q, loads %d; want Applied after one load", gotA.Status.Phase, prov.loadsOf(cfgA))
	}
	if prov.loadsOf(cfgB) != 1 {
		t.Fatalf("b loaded %d times, want 1 (only before it saw a)", prov.loadsOf(cfgB))
	}

	before := execCount(prov)
	mustReconcileOnLock(t, r, api, "b", prov)
	if execCount(prov) != before {
		t.Fatal("b dispatched again after the conflict")
	}
	expectTargetConflict(t, fetchConfig(t, api, "b"), "a")
}

// A config in a busy retry that learns it is in conflict stops: the conflict
// wins over the busy requeue, the ApplyDeferred condition goes, and no dispatch
// follows.
func TestTargetConflict_BusyRetryEndsInConflict(t *testing.T) {
	api, _ := newConflictFixture(t, conflictConfig("a", 0), conflictConfig("b", 0))
	prov := newGuestLockProvider()
	prov.holder = 99 // another run holds the router

	early := &VRouterConfigReconciler{Client: &cacheWithoutConfig{Client: api, hidden: "a"}, Scheme: api.Scheme()}
	mustReconcileOnLock(t, early, api, "b", prov) // dispatch, busy
	mustReconcileOnLock(t, early, api, "b", prov) // poll: busy, Pending
	gotB := fetchConfig(t, api, "b")
	if meta.FindStatusCondition(gotB.Status.Conditions, vrouterv1.ConditionApplyDeferred) == nil {
		t.Fatalf("setup: b phase %q, message %q; want a busy retry", gotB.Status.Phase, gotB.Status.Message)
	}

	r := &VRouterConfigReconciler{Client: api, Scheme: api.Scheme()}
	before := execCount(prov)
	mustReconcileOnLock(t, r, api, "b", prov) // the busy requeue
	if execCount(prov) != before {
		t.Fatal("the busy requeue of b dispatched after a reached the cache")
	}
	gotB = fetchConfig(t, api, "b")
	expectTargetConflict(t, gotB, "a")
	if meta.FindStatusCondition(gotB.Status.Conditions, vrouterv1.ConditionApplyDeferred) != nil {
		t.Fatal("b kept the ApplyDeferred condition in conflict")
	}
}

// A younger config that still runs on the router when it learns of the
// conflict (an upgrade, or a retarget of an older config) asks the active
// config to apply again. The active one waits for the lock and loads last.
func TestTargetConflict_RunningLoserMakesActiveLoadLast(t *testing.T) {
	api, _ := newConflictFixture(t, conflictConfig("older", 0), conflictConfig("younger", 1))
	prov := newGuestLockProvider()
	cfgOlder := fetchConfig(t, api, "older").Spec.Config
	r := &VRouterConfigReconciler{Client: api, Scheme: api.Scheme()}

	older := fetchConfig(t, api, "older")
	older.Status.Phase = vrouterv1.PhaseApplied
	older.Status.ObservedGeneration = older.Generation
	if err := api.Status().Update(t.Context(), older); err != nil {
		t.Fatal(err)
	}
	// The younger config is running on the router.
	pid, _ := prov.ExecScript(t.Context(), fetchConfig(t, api, "younger").Spec.Config, "", true)
	younger := fetchConfig(t, api, "younger")
	younger.Status.Phase = vrouterv1.PhaseApplying
	younger.Status.ExecPID = pid
	younger.Status.ObservedGeneration = younger.Generation
	if err := api.Status().Update(t.Context(), younger); err != nil {
		t.Fatal(err)
	}

	mustReconcileOnLock(t, r, api, "younger", prov)
	expectTargetConflict(t, fetchConfig(t, api, "younger"), "older")
	if got := fetchConfig(t, api, "older"); got.Status.ObservedGeneration != 0 {
		t.Fatalf("older: observedGeneration %d, want 0", got.Status.ObservedGeneration)
	}

	mustReconcileOnLock(t, r, api, "older", prov) // dispatch, busy
	mustReconcileOnLock(t, r, api, "older", prov) // busy, Pending
	if prov.loadsOf(cfgOlder) != 0 {
		t.Fatal("older loaded while the younger run held the router")
	}
	prov.finish()
	mustReconcileOnLock(t, r, api, "older", prov)
	prov.finish()
	mustReconcileOnLock(t, r, api, "older", prov)
	got := fetchConfig(t, api, "older")
	if got.Status.Phase != vrouterv1.PhaseApplied || got.Status.ObservedGeneration != got.Generation ||
		prov.loadsOf(cfgOlder) != 1 {
		t.Fatalf("older: phase %q, observedGeneration %d, loads %d; want Applied, %d, 1",
			got.Status.Phase, got.Status.ObservedGeneration, prov.loadsOf(cfgOlder), got.Generation)
	}
}

// staleConfigCache returns, in its first VRouterConfig list, an old copy of
// one config.
type staleConfigCache struct {
	client.Client
	stale *vrouterv1.VRouterConfig
}

func (c *staleConfigCache) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	cfgs, ok := list.(*vrouterv1.VRouterConfigList)
	if !ok || c.stale == nil {
		return nil
	}
	for i := range cfgs.Items {
		if cfgs.Items[i].Name == c.stale.Name {
			c.stale.DeepCopyInto(&cfgs.Items[i])
		}
	}
	c.stale = nil
	return nil
}

// The re-apply request is decided from the cached copy of the active config.
// From a stale copy it fails with a conflict, and the loser records nothing
// yet, so its next reconcile asks again and succeeds.
func TestTargetConflict_ReapplyRequestFromStaleCopyIsRetried(t *testing.T) {
	api, _ := newConflictFixture(t, conflictConfig("older", 0), conflictConfig("younger", 1))
	for _, name := range []string{"older", "younger"} {
		c := fetchConfig(t, api, name)
		c.Status.Phase = vrouterv1.PhaseApplied
		c.Status.ObservedGeneration = c.Generation
		if err := api.Status().Update(t.Context(), c); err != nil {
			t.Fatal(err)
		}
	}
	stale := fetchConfig(t, api, "older")
	moved := stale.DeepCopy()
	marker := metav1.NewTime(conflictEpoch.Add(time.Hour))
	moved.Status.LastAppliedTime = &marker
	if err := api.Status().Update(t.Context(), moved); err != nil {
		t.Fatal(err)
	}

	r := &VRouterConfigReconciler{Client: &staleConfigCache{Client: api, stale: stale}, Scheme: api.Scheme()}
	cfg := fetchConfig(t, api, "younger")
	if _, err := r.stopOnTargetConflict(t.Context(), cfg); !apierrors.IsConflict(err) {
		t.Fatalf("first reconcile of younger = %v, want a conflict", err)
	}
	if got := fetchConfig(t, api, "younger"); got.Status.Phase != vrouterv1.PhaseApplied {
		t.Fatalf("younger after the rejected request: phase %q, want unchanged Applied", got.Status.Phase)
	}

	cfg = fetchConfig(t, api, "younger")
	if done, err := r.stopOnTargetConflict(t.Context(), cfg); !done || err != nil {
		t.Fatalf("second reconcile of younger = %v, %v; want true, nil", done, err)
	}
	expectTargetConflict(t, fetchConfig(t, api, "younger"), "older")
	if got := fetchConfig(t, api, "older"); got.Status.ObservedGeneration != 0 || got.Status.LastAppliedTime == nil ||
		!got.Status.LastAppliedTime.Equal(&marker) {
		t.Fatalf("older: observedGeneration %d, lastAppliedTime %v; want 0 and the newer write kept",
			got.Status.ObservedGeneration, got.Status.LastAppliedTime)
	}
}

// setConfigStatus writes phase, observedGeneration and an Applied condition
// with reason into the status of the named config.
func setConfigStatus(t *testing.T, api client.Client, name, phase, reason string) {
	t.Helper()
	c := fetchConfig(t, api, name)
	c.Status.Phase = phase
	c.Status.ObservedGeneration = c.Generation
	status := metav1.ConditionFalse
	if phase == vrouterv1.PhaseApplied {
		status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
		Type: vrouterv1.ConditionApplied, Status: status, Reason: reason, ObservedGeneration: c.Generation,
	})
	if err := api.Status().Update(t.Context(), c); err != nil {
		t.Fatal(err)
	}
}

// A Failed run can have changed the router: a marker failure after a commit
// that exited 0, or a run that timed out and still runs in the guest. A
// younger config that failed that way makes the active config apply again.
// A failed transfer counts the same: its start command ran in the guest, and
// the rule does not depend on what that command reports. A config that
// failed before any script reached the guest does not.
func TestTargetConflict_FailedYoungerConfig(t *testing.T) {
	for _, tc := range []struct {
		reason    string
		wantLoads int
	}{
		{"ConfigFailed", 1},
		{"ApplyTimeout", 1},
		{reasonTransferFailed, 1},
		{reasonConfigTooLarge, 0},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			api, _ := newConflictFixture(t, conflictConfig("older", 0), conflictConfig("younger", 1))
			prov := newGuestLockProvider()
			cfgOlder := fetchConfig(t, api, "older").Spec.Config
			setConfigStatus(t, api, "older", vrouterv1.PhaseApplied, "ConfigApplied")
			setConfigStatus(t, api, "younger", vrouterv1.PhaseFailed, tc.reason)
			r := &VRouterConfigReconciler{Client: api, Scheme: api.Scheme()}

			mustReconcileOnLock(t, r, api, "younger", prov)
			expectTargetConflict(t, fetchConfig(t, api, "younger"), "older")
			for range 2 {
				mustReconcileOnLock(t, r, api, "older", prov)
				prov.finish()
			}
			mustReconcileOnLock(t, r, api, "older", prov)
			if n := prov.loadsOf(cfgOlder); n != tc.wantLoads {
				t.Fatalf("older loaded %d times, want %d", n, tc.wantLoads)
			}
			if got := fetchConfig(t, api, "older"); got.Status.Phase != vrouterv1.PhaseApplied {
				t.Fatalf("older: phase %q, want Applied", got.Status.Phase)
			}
		})
	}
}

// A Failed config is not retried on its own. When it is the active config
// and a younger config that ran on the router stops, it is dispatched once
// more, because the router may hold the younger configuration.
func TestTargetConflict_FailedActiveConfigIsDispatchedOnceMore(t *testing.T) {
	api, _ := newConflictFixture(t, conflictConfig("older", 0), conflictConfig("younger", 1))
	prov := newGuestLockProvider()
	cfgOlder := fetchConfig(t, api, "older").Spec.Config
	setConfigStatus(t, api, "older", vrouterv1.PhaseFailed, "ConfigFailed")
	setConfigStatus(t, api, "younger", vrouterv1.PhaseApplied, "ConfigApplied")
	r := &VRouterConfigReconciler{Client: api, Scheme: api.Scheme()}

	if err := reconcileOnLock(t, r, api, "older", prov); err != nil {
		t.Fatal(err)
	}
	if prov.loadsOf(cfgOlder) != 0 {
		t.Fatal("setup: the Failed config was retried before the conflict")
	}
	mustReconcileOnLock(t, r, api, "younger", prov)
	for range 4 {
		if err := reconcileOnLock(t, r, api, "older", prov); err != nil {
			t.Fatal(err)
		}
		prov.finish()
	}
	if n := prov.loadsOf(cfgOlder); n != 1 {
		t.Fatalf("older loaded %d times, want 1", n)
	}
	if got := fetchConfig(t, api, "older"); got.Status.Phase != vrouterv1.PhaseApplied {
		t.Fatalf("older: phase %q, want Applied", got.Status.Phase)
	}
}

// The re-apply request is written even when the cached copy of the active
// config already shows observedGeneration 0, so that a stale copy is caught
// by the resourceVersion check and not taken as a request already made.
func TestTargetConflict_StaleZeroObservedGenerationIsChecked(t *testing.T) {
	api, _ := newConflictFixture(t, conflictConfig("older", 0), conflictConfig("younger", 1))
	stale := fetchConfig(t, api, "older") // observedGeneration 0, Pending
	setConfigStatus(t, api, "older", vrouterv1.PhaseApplied, "ConfigApplied")
	setConfigStatus(t, api, "younger", vrouterv1.PhaseApplied, "ConfigApplied")

	r := &VRouterConfigReconciler{Client: &staleConfigCache{Client: api, stale: stale}, Scheme: api.Scheme()}
	cfg := fetchConfig(t, api, "younger")
	_, err := r.stopOnTargetConflict(t.Context(), cfg)
	if !apierrors.IsConflict(err) {
		t.Fatalf("reconcile of younger on a stale copy of older = %v, want a conflict", err)
	}
	// The conflict is on the active config, not on the reconciled one.
	logged := logConflict(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cfg)}, err)
	if !strings.Contains(logged.Error(), "VRouterConfig default/older changed") {
		t.Fatalf("returned error %q, want it to name default/older", logged)
	}
	if got := fetchConfig(t, api, "younger"); got.Status.Phase != vrouterv1.PhaseApplied {
		t.Fatalf("younger: phase %q, want unchanged Applied", got.Status.Phase)
	}
	cfg = fetchConfig(t, api, "younger")
	if done, err := r.stopOnTargetConflict(t.Context(), cfg); !done || err != nil {
		t.Fatalf("second reconcile of younger = %v, %v; want true, nil", done, err)
	}
	if got := fetchConfig(t, api, "older"); got.Status.ObservedGeneration != 0 {
		t.Fatalf("older: observedGeneration %d, want 0", got.Status.ObservedGeneration)
	}
}
