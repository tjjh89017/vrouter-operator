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
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// should keep the unconfirmed count when the status write of a final outcome
// fails, and remove it once the write succeeds. The next reconcile after a
// failed write sees the same unconfirmed state: without the count, a
// generation could get more than maxUnconfirmedDispatches dispatches.
func TestUnconfirmedRecord_KeptWhenTheFinalWriteFails(t *testing.T) {
	rejected := fmt.Errorf("%w: ApplyConfig: InvalidArgument", providertypes.ErrApplyRejected)
	for name, final := range map[string]func(r *VRouterConfigReconciler, cfg *vrouterv1.VRouterConfig,
		prov *scriptedExecProvider) error{
		"final apply error": func(r *VRouterConfigReconciler, cfg *vrouterv1.VRouterConfig, _ *scriptedExecProvider) error {
			_, err := r.failExecError(context.Background(), cfg, reasonApplyRejected, rejected)
			return err
		},
		"apply timeout": func(r *VRouterConfigReconciler, cfg *vrouterv1.VRouterConfig, _ *scriptedExecProvider) error {
			_, err := r.failApplyTimeout(context.Background(), cfg, "apply timed out")
			return err
		},
		"too large": func(r *VRouterConfigReconciler, cfg *vrouterv1.VRouterConfig, _ *scriptedExecProvider) error {
			_, err := r.failConfigTooLarge(context.Background(), cfg, nil, providertypes.ErrScriptTooLarge)
			return err
		},
		"exec result": func(r *VRouterConfigReconciler, cfg *vrouterv1.VRouterConfig, prov *scriptedExecProvider) error {
			_, err := r.pollExecStatus(context.Background(), cfg, prov)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, cl := newFakeReconciler(t, newDaemonTestConfig())
			var failWrites atomic.Bool
			r.Client = interceptor.NewClient(cl.(client.WithWatch), interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object,
					opts ...client.SubResourceUpdateOption) error {
					if failWrites.Load() {
						return apierrors.NewServiceUnavailable("etcd is down")
					}
					return c.SubResource(sub).Update(ctx, obj, opts...)
				},
			})
			// One unconfirmed dispatch, then a second dispatch whose
			// result is a successful exit.
			prov := &scriptedExecProvider{errs: []error{unconfirmedErr()}}
			dispatchAndPoll(t, r, cl, prov, &vrouterv1.VRouterTarget{})
			if _, err := r.dispatchOrPoll(context.Background(), getC1(t, cl), prov, &vrouterv1.VRouterTarget{}); err != nil {
				t.Fatalf("dispatch: %v", err)
			}
			if n := r.unconfirmed.len(); n != 1 {
				t.Fatalf("unconfirmed records = %d before the final write, want 1", n)
			}

			failWrites.Store(true)
			if err := final(r, getC1(t, cl), prov); err == nil {
				t.Fatalf("final write succeeded, want the injected error")
			}
			if n := r.unconfirmed.len(); n != 1 {
				t.Fatalf("unconfirmed records = %d after a failed write, want 1", n)
			}

			failWrites.Store(false)
			if err := final(r, getC1(t, cl), prov); err != nil {
				t.Fatalf("final write: %v", err)
			}
			if n := r.unconfirmed.len(); n != 0 {
				t.Errorf("unconfirmed records = %d after the write, want 0", n)
			}
		})
	}
}

// should remove the unconfirmed count of a config that is gone: a config
// deleted without a finalizer, or whose finalizer another client removed,
// reaches the controller only as NotFound.
func TestUnconfirmedRecord_RemovedWhenConfigIsGone(t *testing.T) {
	r, cl := newFakeReconciler(t, newDaemonTestConfig())
	dispatchAndPoll(t, r, cl, &scriptedExecProvider{errs: []error{unconfirmedErr()}}, &vrouterv1.VRouterTarget{})
	if n := r.unconfirmed.len(); n != 1 {
		t.Fatalf("unconfirmed records = %d after one unconfirmed dispatch, want 1", n)
	}
	cfg := getC1(t, cl)
	if err := cl.Delete(context.Background(), cfg); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := r.reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cfg)}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if n := r.unconfirmed.len(); n != 0 {
		t.Errorf("unconfirmed records = %d after NotFound, want 0", n)
	}
}

// should hold the retry of a config on a remote KubeVirt target like any
// other, keep the dispatch stamp of the failed dispatch while it waits, and
// let the dispatch after the hold stamp its own time, which covers a reboot
// recorded during the wait. Only a dispatch stamps the handled reboot.
func TestRetryHold_RemoteKubeVirtTargetKeepsDispatchStamp(t *testing.T) {
	r, cl := newFakeReconciler(t, newDaemonTestConfig())
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := start
	r.Now = func() time.Time { return now }
	target := &vrouterv1.VRouterTarget{Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
		KubeVirt: &vrouterv1.KubeVirtConfig{Kubeconfig: &vrouterv1.KubeconfigRef{}},
	}}}
	unavailable := fmt.Errorf("%w: connection refused", providertypes.ErrApplyUnavailable)
	prov := &scriptedExecProvider{errs: []error{unavailable}}

	dispatchAndPoll(t, r, cl, prov, target)
	got := getC1(t, cl)
	if got.Status.Phase != vrouterv1.PhasePending || got.Status.LastRebootHandledTime == nil ||
		!got.Status.LastRebootHandledTime.Time.Equal(start) {
		t.Fatalf("after the failed dispatch: phase %q, lastRebootHandledTime %v; want Pending, %v",
			got.Status.Phase, got.Status.LastRebootHandledTime, start)
	}
	if wait := r.dispatchWait(got); wait != daemonRetryInterval {
		t.Fatalf("dispatch wait = %s, want %s", wait, daemonRetryInterval)
	}

	// The guest reboots while the config waits.
	now = start.Add(10 * time.Second)
	reboot := metav1.NewTime(now)
	target.Status.LastRebootTime = &reboot
	now = start.Add(15 * time.Second)
	if wait := r.dispatchWait(getC1(t, cl)); wait != daemonRetryInterval-15*time.Second {
		t.Fatalf("dispatch wait during the hold = %s, want %s", wait, daemonRetryInterval-15*time.Second)
	}
	if h := getC1(t, cl).Status.LastRebootHandledTime; !h.Time.Equal(start) {
		t.Fatalf("lastRebootHandledTime = %v during the hold, want the stamp %v of the failed dispatch", h, start)
	}

	now = start.Add(daemonRetryInterval)
	if wait := r.dispatchWait(getC1(t, cl)); wait != 0 {
		t.Fatalf("dispatch wait at the end of the hold = %s, want 0", wait)
	}
	dispatchAndPoll(t, r, cl, prov, target)
	got = getC1(t, cl)
	if got.Status.Phase != vrouterv1.PhaseApplied || !got.Status.LastRebootHandledTime.Time.Equal(now) ||
		got.Status.LastRebootHandledTime.Before(&reboot) {
		t.Fatalf("after the retry: phase %q, lastRebootHandledTime %v; want Applied, %v after the reboot %v",
			got.Status.Phase, got.Status.LastRebootHandledTime, now, reboot)
	}
	if prov.dispatches != 2 {
		t.Errorf("dispatches = %d, want 2", prov.dispatches)
	}
}

// should leave the reboot stamps of a vrouter-daemon config as the target
// records them: a daemon dispatch stamps the target's LastRebootTime, and a
// retry reset or an unconfirmed failure changes neither the stamp nor the
// target.
func TestDaemonRetry_LeavesRebootStampsAlone(t *testing.T) {
	r, cl := newFakeReconciler(t, newDaemonTestConfig())
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r.Now = func() time.Time {
		clock = clock.Add(time.Minute)
		return clock
	}
	reboot := metav1.NewTime(time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC))
	target := &vrouterv1.VRouterTarget{
		Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
			Type:   vrouterv1.ProviderVRouterDaemon,
			Daemon: &vrouterv1.DaemonConfig{Address: "127.0.0.1:1", AgentID: "agent-1"},
		}},
		Status: vrouterv1.VRouterTargetStatus{LastRebootTime: &reboot},
	}
	unavailable := fmt.Errorf("%w: connection refused", providertypes.ErrApplyUnavailable)
	prov := &scriptedExecProvider{errs: []error{unavailable, unconfirmedErr(), unconfirmedErr(), unconfirmedErr()}}
	for getC1(t, cl).Status.Phase != vrouterv1.PhaseFailed && prov.dispatches < 10 {
		dispatchAndPoll(t, r, cl, prov, target)
		if h := getC1(t, cl).Status.LastRebootHandledTime; h == nil || !h.Time.Equal(reboot.Time) {
			t.Fatalf("after dispatch %d: lastRebootHandledTime %v, want the target's %v", prov.dispatches, h, reboot)
		}
	}
	if prov.dispatches != 1+maxUnconfirmedDispatches {
		t.Errorf("dispatches = %d, want %d", prov.dispatches, 1+maxUnconfirmedDispatches)
	}
	if !target.Status.LastRebootTime.Equal(&reboot) {
		t.Errorf("target lastRebootTime = %v, want %v", target.Status.LastRebootTime, reboot)
	}
}
