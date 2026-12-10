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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	controlpb "github.com/tjjh89017/vrouter-daemon/gen/go/controlpb"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider/daemon"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// controlServer is an in-process vrouter-daemon ControlService. apply answers
// every ApplyConfig call; calls counts them.
type controlServer struct {
	controlpb.UnimplementedControlServiceServer
	apply func() (*controlpb.ApplyConfigResponse, error)
	calls atomic.Int32
}

func (s *controlServer) ApplyConfig(context.Context, *controlpb.ApplyConfigRequest) (*controlpb.ApplyConfigResponse, error) {
	s.calls.Add(1)
	return s.apply()
}

// startControlServer serves s on a loopback port and returns a daemon
// provider connected to it through gRPC.
func startControlServer(t *testing.T, s *controlServer) *daemon.Provider {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer()
	controlpb.RegisterControlServiceServer(srv, s)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	prov, err := daemon.New(&vrouterv1.DaemonConfig{Address: lis.Addr().String(), AgentID: "agent-1", TimeoutSeconds: 5})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	return prov
}

// reconcileDaemonConfig runs dispatchOrPoll on a fresh copy of config c1, as
// the reconcile loop does, until the config has no exec in flight and is
// Applied or Failed for its generation, or until timeout. It returns the
// last copy.
func reconcileDaemonConfig(t *testing.T, r *VRouterConfigReconciler, cl client.Client,
	prov *daemon.Provider, timeout time.Duration) *vrouterv1.VRouterConfig {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(timeout)
	var cfg vrouterv1.VRouterConfig
	for {
		if err := cl.Get(ctx, k8stypes.NamespacedName{Name: "c1", Namespace: "default"}, &cfg); err != nil {
			t.Fatalf("get config: %v", err)
		}
		done := cfg.Status.ExecPID == 0 && cfg.Status.ObservedGeneration == cfg.Generation &&
			(cfg.Status.Phase == vrouterv1.PhaseApplied || cfg.Status.Phase == vrouterv1.PhaseFailed)
		if done || time.Now().After(deadline) {
			return &cfg
		}
		_, _ = r.dispatchOrPoll(ctx, &cfg, prov, &vrouterv1.VRouterTarget{})
		time.Sleep(2 * time.Millisecond)
	}
}

func newDaemonTestConfig() *vrouterv1.VRouterConfig {
	return &vrouterv1.VRouterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "default", Generation: 1},
		Spec: vrouterv1.VRouterConfigSpec{
			TargetRef: vrouterv1.NameRef{Name: "r1"},
			Config:    "interfaces { }",
		},
		Status: vrouterv1.VRouterConfigStatus{Phase: vrouterv1.PhasePending},
	}
}

// should end an ApplyConfig call that the daemon rejects with a final gRPC
// status as Failed after one call, with the code and the daemon's text in
// the status, and dispatch again only for a new generation.
func TestDaemonApplyConfig_RejectedEndsFailedOnce(t *testing.T) {
	server := &controlServer{apply: func() (*controlpb.ApplyConfigResponse, error) {
		return nil, status.Error(codes.InvalidArgument, "config_payload is required")
	}}
	prov := startControlServer(t, server)
	r, cl := newFakeReconciler(t, newDaemonTestConfig())

	got := reconcileDaemonConfig(t, r, cl, prov, 3*time.Second)
	// More reconciles of the same generation must not call the daemon again.
	for range 5 {
		_, _ = r.dispatchOrPoll(context.Background(), got, prov, &vrouterv1.VRouterTarget{})
	}

	if n := server.calls.Load(); n != 1 {
		t.Errorf("ApplyConfig calls = %d, want 1 for one generation", n)
	}
	if got.Status.Phase != vrouterv1.PhaseFailed || got.Status.ExecPID != 0 || got.Status.ObservedGeneration != 1 {
		t.Fatalf("status = phase %q, execPID %d, observedGeneration %d; want Failed, 0, 1",
			got.Status.Phase, got.Status.ExecPID, got.Status.ObservedGeneration)
	}
	cond := findAppliedCondition(got.Status.Conditions)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "ApplyRejected" || cond.ObservedGeneration != 1 {
		t.Fatalf("Applied condition = %+v, want False/ApplyRejected for generation 1", cond)
	}
	for _, want := range []string{"InvalidArgument", "config_payload is required"} {
		if !strings.Contains(got.Status.Message, want) {
			t.Errorf("status.message = %q, want it to contain %q", got.Status.Message, want)
		}
	}

	// A spec change dispatches again.
	got.Generation = 2
	got.Spec.Config = "interfaces { loopback lo }"
	if err := cl.Update(context.Background(), got); err != nil {
		t.Fatalf("update spec: %v", err)
	}
	got = reconcileDaemonConfig(t, r, cl, prov, 3*time.Second)
	if n := server.calls.Load(); n != 2 || got.Status.ObservedGeneration != 2 || got.Status.Phase != vrouterv1.PhaseFailed {
		t.Errorf("after a spec change: %d calls, observedGeneration %d, phase %q; want 2, 2, Failed",
			n, got.Status.ObservedGeneration, got.Status.Phase)
	}
}

// should end an ApplyConfig call that the daemon ends with DeadlineExceeded
// (the agent did not answer within timeoutSeconds) as Failed with reason
// ApplyTimeout, like an apply timeout of the other providers.
func TestDaemonApplyConfig_DeadlineExceededEndsApplyTimeout(t *testing.T) {
	server := &controlServer{apply: func() (*controlpb.ApplyConfigResponse, error) {
		return nil, status.Error(codes.DeadlineExceeded, `apply_config timed out for agent "agent-1"`)
	}}
	prov := startControlServer(t, server)
	r, cl := newFakeReconciler(t, newDaemonTestConfig())

	got := reconcileDaemonConfig(t, r, cl, prov, 3*time.Second)

	if n := server.calls.Load(); n != 1 {
		t.Errorf("ApplyConfig calls = %d, want 1", n)
	}
	cond := findAppliedCondition(got.Status.Conditions)
	if got.Status.Phase != vrouterv1.PhaseFailed || cond == nil || cond.Reason != "ApplyTimeout" {
		t.Fatalf("phase %q, Applied condition %+v; want Failed, ApplyTimeout", got.Status.Phase, cond)
	}
	if !strings.Contains(got.Status.Message, "timed out for agent") {
		t.Errorf("status.message = %q, want the daemon's text", got.Status.Message)
	}
}

// should not report a configuration as applied when the daemon answers that
// it did not deliver it to the agent: success false, exit code 0, and an
// error message.
func TestDaemonApplyConfig_NotDeliveredIsNotApplied(t *testing.T) {
	server := &controlServer{apply: func() (*controlpb.ApplyConfigResponse, error) {
		return &controlpb.ApplyConfigResponse{ErrorMessage: `agent "agent-1" not connected`}, nil
	}}
	prov := startControlServer(t, server)
	r, cl := newFakeReconciler(t, newDaemonTestConfig())

	got := reconcileDaemonConfig(t, r, cl, prov, 300*time.Millisecond)

	if got.Status.Phase == vrouterv1.PhaseApplied {
		t.Fatalf("phase Applied for an apply the daemon did not deliver; status %+v", got.Status)
	}
}

// scriptedExecProvider answers the poll of the n-th dispatch with errs[n],
// or with a successful exit when errs has no entry for it.
type scriptedExecProvider struct {
	errs       []error
	dispatches int
}

func (*scriptedExecProvider) IsVMRunning(context.Context) (bool, error) { return true, nil }
func (*scriptedExecProvider) CheckReady(context.Context) error          { return nil }
func (p *scriptedExecProvider) ExecScript(context.Context, string, string, bool) (int64, error) {
	p.dispatches++
	return int64(p.dispatches), nil
}
func (p *scriptedExecProvider) GetExecStatus(_ context.Context, pid int64) (*providertypes.ExecStatus, error) {
	if int(pid) <= len(p.errs) {
		return nil, p.errs[pid-1]
	}
	return &providertypes.ExecStatus{Exited: true}, nil
}

// should dispatch the same generation again after the daemon was not
// available, keep the last error in the RouterBusy condition across the
// next dispatch, and remove it once the apply succeeds.
func TestPollExecStatus_DaemonUnavailableRetriesAndRecovers(t *testing.T) {
	cfg := newDaemonTestConfig()
	r, cl := newFakeReconciler(t, cfg)
	unavailable := fmt.Errorf("%w: ApplyConfig: rpc error: code = Unavailable desc = connection refused",
		providertypes.ErrApplyUnavailable)
	prov := &scriptedExecProvider{errs: []error{unavailable, unavailable}}
	ctx := context.Background()
	get := func() *vrouterv1.VRouterConfig {
		var got vrouterv1.VRouterConfig
		if err := cl.Get(ctx, k8stypes.NamespacedName{Name: "c1", Namespace: "default"}, &got); err != nil {
			t.Fatalf("get config: %v", err)
		}
		return &got
	}

	var since metav1.Time
	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := r.dispatchOrPoll(ctx, get(), prov, &vrouterv1.VRouterTarget{}); err != nil {
			t.Fatalf("dispatch %d: %v", attempt, err)
		}
		result, err := r.dispatchOrPoll(ctx, get(), prov, &vrouterv1.VRouterTarget{})
		if err != nil || result.RequeueAfter == 0 {
			t.Fatalf("poll %d = %+v, %v; want a requeue and no error", attempt, result, err)
		}
		got := get()
		busy := meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionRouterBusy)
		applied := findAppliedCondition(got.Status.Conditions)
		if got.Status.Phase != vrouterv1.PhasePending || got.Status.ExecPID != 0 ||
			busy == nil || busy.Status != metav1.ConditionTrue || busy.Reason != "DaemonUnavailable" ||
			applied == nil || applied.Reason != "DaemonUnavailable" {
			t.Fatalf("after failure %d: phase %q, execPID %d, RouterBusy %+v, Applied %+v; want Pending, 0, True and DaemonUnavailable",
				attempt, got.Status.Phase, got.Status.ExecPID, busy, applied)
		}
		if !strings.Contains(got.Status.Message, "connection refused") || !strings.Contains(busy.Message, "connection refused") {
			t.Errorf("after failure %d: message %q, RouterBusy message %q; want the daemon's error", attempt, got.Status.Message, busy.Message)
		}
		if attempt == 1 {
			since = busy.LastTransitionTime
		} else if !busy.LastTransitionTime.Equal(&since) {
			t.Errorf("RouterBusy lastTransitionTime moved from %v to %v; want the time of the first failure", since, busy.LastTransitionTime)
		}
	}

	// The third dispatch succeeds.
	if _, err := r.dispatchOrPoll(ctx, get(), prov, &vrouterv1.VRouterTarget{}); err != nil {
		t.Fatalf("dispatch 3: %v", err)
	}
	if busy := meta.FindStatusCondition(get().Status.Conditions, vrouterv1.ConditionRouterBusy); busy == nil ||
		!strings.Contains(busy.Message, "connection refused") {
		t.Errorf("RouterBusy while dispatch 3 runs = %+v, want the last error kept", busy)
	}
	if _, err := r.dispatchOrPoll(ctx, get(), prov, &vrouterv1.VRouterTarget{}); err != nil {
		t.Fatalf("poll 3: %v", err)
	}
	got := get()
	if got.Status.Phase != vrouterv1.PhaseApplied || prov.dispatches != 3 ||
		meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionRouterBusy) != nil {
		t.Fatalf("final: phase %q, %d dispatches, conditions %+v; want Applied, 3, no RouterBusy",
			got.Status.Phase, prov.dispatches, got.Status.Conditions)
	}
}

// should bound the status message and the condition messages when the
// provider's error is longer than the status limit.
func TestPollExecStatus_ApplyErrorMessageIsBounded(t *testing.T) {
	long := strings.Repeat("x", 4*providertypes.MaxStatusMessage)
	for _, sentinel := range []error{providertypes.ErrApplyRejected, providertypes.ErrApplyTimedOut, providertypes.ErrApplyUnavailable} {
		t.Run(sentinel.Error(), func(t *testing.T) {
			cfg := newDaemonTestConfig()
			r, cl := newFakeReconciler(t, cfg)
			prov := &scriptedExecProvider{errs: []error{fmt.Errorf("%w: %s", sentinel, long)}}
			ctx := context.Background()
			if _, err := r.dispatchOrPoll(ctx, cfg, prov, &vrouterv1.VRouterTarget{}); err != nil {
				t.Fatalf("dispatch: %v", err)
			}
			if _, err := r.dispatchOrPoll(ctx, cfg, prov, &vrouterv1.VRouterTarget{}); err != nil {
				t.Fatalf("poll: %v", err)
			}
			var got vrouterv1.VRouterConfig
			if err := cl.Get(ctx, k8stypes.NamespacedName{Name: "c1", Namespace: "default"}, &got); err != nil {
				t.Fatalf("get config: %v", err)
			}
			limit := providertypes.MaxStatusMessage + 100
			if len(got.Status.Message) > limit {
				t.Errorf("status.message is %d bytes, want at most %d", len(got.Status.Message), limit)
			}
			for _, c := range got.Status.Conditions {
				if len(c.Message) > limit {
					t.Errorf("condition %s message is %d bytes, want at most %d", c.Type, len(c.Message), limit)
				}
			}
		})
	}
}
