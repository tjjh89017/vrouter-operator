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
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	controlpb "github.com/tjjh89017/vrouter-daemon/gen/go/controlpb"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// meteredDaemon is an in-process vrouter-daemon ControlService whose agent
// is always connected and whose ApplyConfig always fails as unavailable. It
// records the simulated time of each ApplyConfig call.
type meteredDaemon struct {
	controlpb.UnimplementedControlServiceServer
	clock *simClock

	mu    sync.Mutex
	calls []time.Time
}

func (d *meteredDaemon) IsConnected(context.Context, *controlpb.IsConnectedRequest) (*controlpb.IsConnectedResponse, error) {
	return &controlpb.IsConnectedResponse{Connected: true}, nil
}

func (d *meteredDaemon) ApplyConfig(context.Context, *controlpb.ApplyConfigRequest) (*controlpb.ApplyConfigResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, d.clock.Now())
	return nil, status.Error(codes.Unavailable, "connection refused")
}

func (d *meteredDaemon) callTimes() []time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.calls)
}

// newDaemonSimManager runs cfg against d through the real daemon provider,
// with target r1 of type vrouter-daemon, in the simulated manager.
func newDaemonSimManager(t *testing.T, cfg *vrouterv1.VRouterConfig, d *meteredDaemon,
	edit func(*vrouterv1.VRouterTarget)) *simManager {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer()
	controlpb.RegisterControlServiceServer(srv, d)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	target := &vrouterv1.VRouterTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "default"},
		Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
			Type:   vrouterv1.ProviderVRouterDaemon,
			Daemon: &vrouterv1.DaemonConfig{Address: lis.Addr().String(), AgentID: "agent-1", TimeoutSeconds: 5},
		}},
	}
	if edit != nil {
		edit(target)
	}
	scheme := runtime.NewScheme()
	if err := vrouterv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	api := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&vrouterv1.VRouterConfig{}, &vrouterv1.VRouterTarget{}).
		WithObjects(cfg, target).Build()
	return &simManager{
		t: t, r: &VRouterConfigReconciler{Client: api, Scheme: scheme, Now: d.clock.Now}, api: api, clock: d.clock,
		req:    ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cfg)},
		queued: true,
	}
}

// checkCallGaps fails when two ApplyConfig calls are less than
// daemonRetryInterval apart, or when there are more than span allows.
func checkCallGaps(t *testing.T, calls []time.Time, span time.Duration) {
	t.Helper()
	if limit := int(span/daemonRetryInterval) + 1; len(calls) > limit {
		t.Fatalf("%d ApplyConfig calls in %s, want at most %d (one per %s)", len(calls), span, limit, daemonRetryInterval)
	}
	for i := 1; i < len(calls); i++ {
		if gap := calls[i].Sub(calls[i-1]); gap < daemonRetryInterval {
			t.Fatalf("call %d came %s after call %d, want at least %s", i+1, gap, i, daemonRetryInterval)
		}
	}
}

// A daemon that is never available gets at most one ApplyConfig call per
// daemonRetryInterval, although each reset writes the status, which queues
// the config again at once, and the poll that reads the failure runs
// without the dispatch gate.
func TestDaemonUnavailable_AtMostOneCallPerRetryInterval(t *testing.T) {
	d := &meteredDaemon{clock: newSimClock()}
	m := newDaemonSimManager(t, pendingConfig(), d, nil)

	span := 5 * time.Minute
	m.runUntil(d.clock.Now().Add(span), nil)

	calls := d.callTimes()
	t.Logf("%d ApplyConfig calls in %s, %d reconciles", len(calls), span, m.runs)
	checkCallGaps(t, calls, span)
	if want := int(span/daemonRetryInterval) - 1; len(calls) < want {
		t.Fatalf("%d calls in %s, want at least %d: the config must keep retrying", len(calls), span, want)
	}
	got := readC1(t, m.api)
	if got.Status.Phase != vrouterv1.PhasePending && got.Status.Phase != vrouterv1.PhaseApplying {
		t.Errorf("phase = %q, want Pending or Applying while the daemon is unavailable", got.Status.Phase)
	}
}

// An Applied config that a target reboot or requestReapply makes apply once
// more, and whose apply then finds the daemon unavailable, is held like any
// other retry: after the reset its phase is Pending, so the reconcile does
// not release the hold.
func TestDaemonUnavailable_ReapplyOfAppliedConfigIsHeld(t *testing.T) {
	applied := func() *vrouterv1.VRouterConfig {
		cfg := lockTestConfig(vrouterv1.PhaseApplied, 0)
		cfg.CreationTimestamp = metav1.NewTime(conflictEpoch.Add(10 * time.Second))
		return cfg
	}
	for name, setup := range map[string]struct {
		cfg  func() *vrouterv1.VRouterConfig
		edit func(*vrouterv1.VRouterTarget)
	}{
		"target reboot": {cfg: applied, edit: func(target *vrouterv1.VRouterTarget) {
			reboot := metav1.NewTime(conflictEpoch)
			target.Status.LastRebootTime = &reboot
		}},
		"requestReapply": {cfg: func() *vrouterv1.VRouterConfig {
			cfg := applied()
			cfg.Status.ObservedGeneration = 0
			return cfg
		}},
	} {
		t.Run(name, func(t *testing.T) {
			d := &meteredDaemon{clock: newSimClock()}
			m := newDaemonSimManager(t, setup.cfg(), d, setup.edit)
			span := 2 * time.Minute
			m.runUntil(d.clock.Now().Add(span), nil)
			calls := d.callTimes()
			if len(calls) < 2 {
				t.Fatalf("%d calls in %s, want the re-apply and its retries", len(calls), span)
			}
			checkCallGaps(t, calls, span)
		})
	}
}

// should key the hold on the generation that the next dispatch sends also
// when requestReapply set observedGeneration to 0 while the script ran, and
// name that generation in the message.
func TestRetryHold_KeyedOnDispatchedGeneration(t *testing.T) {
	inFlight := func() *vrouterv1.VRouterConfig {
		cfg := lockTestConfig(vrouterv1.PhaseApplying, 41)
		cfg.Generation = 2
		cfg.Status.ObservedGeneration = 0
		return cfg
	}
	for name, reset := range map[string]func(r *VRouterConfigReconciler, cfg *vrouterv1.VRouterConfig) (ctrl.Result, error){
		"busy": func(r *VRouterConfigReconciler, cfg *vrouterv1.VRouterConfig) (ctrl.Result, error) {
			return r.resetApplyBusy(context.Background(), cfg)
		},
		"daemon unavailable": func(r *VRouterConfigReconciler, cfg *vrouterv1.VRouterConfig) (ctrl.Result, error) {
			return r.resetForRetry(context.Background(), cfg, reasonDaemonUnavailable,
				fmt.Errorf("%w: connection refused", providertypes.ErrApplyUnavailable))
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, api := newFakeReconciler(t, inFlight())
			res, err := reset(r, readC1(t, api))
			if err != nil || res.RequeueAfter <= 0 {
				t.Fatalf("reset = %+v, %v; want a requeue and no error", res, err)
			}
			got := readC1(t, api)
			if wait := r.dispatchWait(got); wait <= 0 {
				t.Fatalf("dispatchWait = %s after the reset, want the retry interval", wait)
			}
			if !strings.Contains(got.Status.Message, "generation 2 is dispatched") {
				t.Errorf("message = %q, want generation 2", got.Status.Message)
			}
		})
	}
}

// should hold the next dispatch for daemonRetryInterval and return no error,
// so that controller-runtime honors the RequeueAfter.
func TestResetForRetry_HoldsWithoutError(t *testing.T) {
	r, api := newFakeReconciler(t, lockTestConfig(vrouterv1.PhaseApplying, 41))
	res, err := r.resetForRetry(context.Background(), readC1(t, api), reasonDaemonUnavailable,
		fmt.Errorf("%w: connection refused", providertypes.ErrApplyUnavailable))
	if err != nil || res.RequeueAfter != daemonRetryInterval {
		t.Fatalf("resetForRetry = %+v, %v; want RequeueAfter %s and no error", res, err, daemonRetryInterval)
	}
	if wait := r.dispatchWait(readC1(t, api)); wait <= applyRetryInterval || wait > daemonRetryInterval {
		t.Fatalf("dispatchWait = %s, want about %s", wait, daemonRetryInterval)
	}
}

// The reset record is lost to a conflict: a newer copy no longer shows the
// exec. The hold set before the write stays, and the shorter hold of the
// lost-result reset that follows does not cut it short.
func TestResetForRetry_HoldOutlastsALostRecord(t *testing.T) {
	r, api := newFakeReconciler(t, lockTestConfig(vrouterv1.PhaseApplying, 41))
	stale := readC1(t, api)
	newer := readC1(t, api)
	newer.Status.Message = "newer"
	if err := api.Status().Update(context.Background(), newer); err != nil {
		t.Fatal(err)
	}
	newer = readC1(t, api)
	newer.Status.ExecPID = 0
	if err := api.Status().Update(context.Background(), newer); err != nil {
		t.Fatal(err)
	}
	_, err := r.resetForRetry(context.Background(), stale, reasonDaemonUnavailable,
		fmt.Errorf("%w: connection refused", providertypes.ErrApplyUnavailable))
	if !apierrors.IsConflict(err) {
		t.Fatalf("resetForRetry = %v, want a conflict", err)
	}
	r.retryAfter(readC1(t, api), applyRetryInterval)
	if wait := r.dispatchWait(readC1(t, api)); wait <= applyRetryInterval {
		t.Fatalf("dispatchWait = %s, want the daemon retry interval kept", wait)
	}
}

// should keep the later of two holds of one generation, and let a hold of
// another generation replace it.
func TestDispatchHolds_KeepsTheLaterHold(t *testing.T) {
	var h dispatchHolds
	key := k8stypes.NamespacedName{Namespace: "default", Name: "c1"}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h.hold(key, 1, now.Add(30*time.Second))
	h.hold(key, 1, now.Add(3*time.Second))
	if got := h.remaining(key, 1, now); got != 30*time.Second {
		t.Fatalf("remaining = %s, want 30s", got)
	}
	h.hold(key, 2, now.Add(3*time.Second))
	if got := h.remaining(key, 2, now); got != 3*time.Second {
		t.Fatalf("remaining for generation 2 = %s, want 3s", got)
	}
}

// should remove the count of unconfirmed dispatches when the config becomes
// blocked by an older config on its target.
func TestUnconfirmedRecord_RemovedOnTargetConflict(t *testing.T) {
	older := conflictConfig("a", 0)
	younger := conflictConfig("c1", 10)
	younger.Status = vrouterv1.VRouterConfigStatus{Phase: vrouterv1.PhasePending, ObservedGeneration: 1}
	r, api := newFakeReconciler(t, older, younger)
	r.unconfirmed.add(readC1(t, api))
	done, err := r.stopOnTargetConflict(context.Background(), readC1(t, api))
	if err != nil || !done {
		t.Fatalf("stopOnTargetConflict = %v, %v; want a recorded conflict", done, err)
	}
	if n := r.unconfirmed.len(); n != 0 {
		t.Errorf("unconfirmed records = %d after the conflict, want 0", n)
	}
}
