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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	controlpb "github.com/tjjh89017/vrouter-daemon/gen/go/controlpb"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider"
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
	prov, err := daemon.New(&vrouterv1.DaemonConfig{Address: lis.Addr().String(), AgentID: "agent-1", TimeoutSeconds: 5}, nil)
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

// should treat an ApplyConfig call that the daemon ends with DeadlineExceeded
// as unconfirmed: the agent sent no result within timeoutSeconds, but it may
// have taken the request and run it. The config is dispatched again and is
// Failed after maxUnconfirmedDispatches calls, with the daemon's text.
func TestDaemonApplyConfig_DeadlineExceededIsUnconfirmed(t *testing.T) {
	server := &controlServer{apply: func() (*controlpb.ApplyConfigResponse, error) {
		return nil, status.Error(codes.DeadlineExceeded, `apply_config timed out for agent "agent-1"`)
	}}
	prov := startControlServer(t, server)
	r, cl := newFakeReconciler(t, newDaemonTestConfig())

	got := reconcileDaemonConfig(t, r, cl, prov, 3*time.Second)

	if n := server.calls.Load(); n != maxUnconfirmedDispatches {
		t.Errorf("ApplyConfig calls = %d, want %d", n, maxUnconfirmedDispatches)
	}
	cond := findAppliedCondition(got.Status.Conditions)
	if got.Status.Phase != vrouterv1.PhaseFailed || cond == nil || cond.Reason != "ApplyUnconfirmed" {
		t.Fatalf("phase %q, Applied condition %+v; want Failed, ApplyUnconfirmed", got.Status.Phase, cond)
	}
	for _, want := range []string{"may have applied", "DeadlineExceeded", "timed out for agent"} {
		if !strings.Contains(got.Status.Message, want) {
			t.Errorf("status.message = %q, want it to contain %q", got.Status.Message, want)
		}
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
// available, keep the last error in the ApplyDeferred condition across the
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

	since := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := r.dispatchOrPoll(ctx, get(), prov, &vrouterv1.VRouterTarget{}); err != nil {
			t.Fatalf("dispatch %d: %v", attempt, err)
		}
		if attempt == 2 {
			// Move the first failure an hour back, so that a condition set
			// anew at the second failure would show a different time.
			cur := get()
			meta.FindStatusCondition(cur.Status.Conditions, vrouterv1.ConditionApplyDeferred).LastTransitionTime = since
			if err := cl.Status().Update(ctx, cur); err != nil {
				t.Fatalf("age ApplyDeferred: %v", err)
			}
		}
		result, err := r.dispatchOrPoll(ctx, get(), prov, &vrouterv1.VRouterTarget{})
		if err != nil || result.RequeueAfter == 0 {
			t.Fatalf("poll %d = %+v, %v; want a requeue and no error", attempt, result, err)
		}
		got := get()
		busy := meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionApplyDeferred)
		applied := findAppliedCondition(got.Status.Conditions)
		if got.Status.Phase != vrouterv1.PhasePending || got.Status.ExecPID != 0 ||
			busy == nil || busy.Status != metav1.ConditionTrue || busy.Reason != "DaemonUnavailable" ||
			applied == nil || applied.Reason != "DaemonUnavailable" {
			t.Fatalf("after failure %d: phase %q, execPID %d, ApplyDeferred %+v, Applied %+v; want Pending, 0, True and DaemonUnavailable",
				attempt, got.Status.Phase, got.Status.ExecPID, busy, applied)
		}
		if !strings.Contains(got.Status.Message, "connection refused") || !strings.Contains(busy.Message, "connection refused") {
			t.Errorf("after failure %d: message %q, ApplyDeferred message %q; want the daemon's error", attempt, got.Status.Message, busy.Message)
		}
		if attempt == 2 && !busy.LastTransitionTime.Equal(&since) {
			t.Errorf("ApplyDeferred lastTransitionTime moved from %v to %v; want the time of the first failure", since, busy.LastTransitionTime)
		}
	}

	// The third dispatch succeeds.
	if _, err := r.dispatchOrPoll(ctx, get(), prov, &vrouterv1.VRouterTarget{}); err != nil {
		t.Fatalf("dispatch 3: %v", err)
	}
	if busy := meta.FindStatusCondition(get().Status.Conditions, vrouterv1.ConditionApplyDeferred); busy == nil ||
		!strings.Contains(busy.Message, "connection refused") {
		t.Errorf("ApplyDeferred while dispatch 3 runs = %+v, want the last error kept", busy)
	}
	if _, err := r.dispatchOrPoll(ctx, get(), prov, &vrouterv1.VRouterTarget{}); err != nil {
		t.Fatalf("poll 3: %v", err)
	}
	got := get()
	if got.Status.Phase != vrouterv1.PhaseApplied || prov.dispatches != 3 ||
		meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionApplyDeferred) != nil {
		t.Fatalf("final: phase %q, %d dispatches, conditions %+v; want Applied, 3, no ApplyDeferred",
			got.Status.Phase, prov.dispatches, got.Status.Conditions)
	}
}

// should bound the status message and the condition messages when the
// provider's error is longer than the status limit.
func TestPollExecStatus_ApplyErrorMessageIsBounded(t *testing.T) {
	long := strings.Repeat("x", 4*providertypes.MaxStatusMessage)
	for _, sentinel := range []error{providertypes.ErrApplyRejected, providertypes.ErrApplyUnavailable,
		providertypes.ErrApplyUnconfirmed} {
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

func getC1(t *testing.T, cl client.Client) *vrouterv1.VRouterConfig {
	t.Helper()
	var got vrouterv1.VRouterConfig
	if err := cl.Get(context.Background(), k8stypes.NamespacedName{Name: "c1", Namespace: "default"}, &got); err != nil {
		t.Fatalf("get config: %v", err)
	}
	return &got
}

// dispatchAndPoll runs one dispatch and its poll against target.
func dispatchAndPoll(t *testing.T, r *VRouterConfigReconciler, cl client.Client, prov provider.Provider, target *vrouterv1.VRouterTarget) {
	t.Helper()
	for _, step := range []string{"dispatch", "poll"} {
		if _, err := r.dispatchOrPoll(context.Background(), getC1(t, cl), prov, target); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
	}
}

func unconfirmedErr() error {
	return fmt.Errorf("%w: ApplyConfig: vrouter-daemon reported no result from agent \"agent-1\": context canceled",
		providertypes.ErrApplyUnconfirmed)
}

// should retry an apply whose outcome is unconfirmed, up to
// maxUnconfirmedDispatches dispatches of one generation, then mark it Failed
// with a message that the router may have applied it, and remove the count.
func TestPollExecStatus_UnconfirmedEndsFailedAfterThreeDispatches(t *testing.T) {
	r, cl := newFakeReconciler(t, newDaemonTestConfig())
	prov := &scriptedExecProvider{errs: []error{unconfirmedErr(), unconfirmedErr(), unconfirmedErr(), unconfirmedErr()}}
	target := &vrouterv1.VRouterTarget{}

	for n := 1; n <= 2; n++ {
		dispatchAndPoll(t, r, cl, prov, target)
		got := getC1(t, cl)
		busy := meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionApplyDeferred)
		if got.Status.Phase != vrouterv1.PhasePending || busy == nil || busy.Reason != "ApplyUnconfirmed" {
			t.Fatalf("after unconfirmed dispatch %d: phase %q, ApplyDeferred %+v; want Pending, ApplyUnconfirmed", n, got.Status.Phase, busy)
		}
	}
	dispatchAndPoll(t, r, cl, prov, target)
	got := getC1(t, cl)
	cond := findAppliedCondition(got.Status.Conditions)
	if got.Status.Phase != vrouterv1.PhaseFailed || cond == nil || cond.Reason != "ApplyUnconfirmed" ||
		!strings.Contains(got.Status.Message, "may have applied") || !strings.Contains(got.Status.Message, "context canceled") {
		t.Fatalf("after 3 dispatches: phase %q, Applied %+v, message %q; want Failed, ApplyUnconfirmed, may have applied",
			got.Status.Phase, cond, got.Status.Message)
	}
	if meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionApplyDeferred) != nil {
		t.Errorf("ApplyDeferred kept on a Failed config")
	}
	if n := r.unconfirmed.len(); n != 0 {
		t.Errorf("unconfirmed records = %d after Failed, want 0", n)
	}
	// No further dispatch for the same generation.
	dispatchAndPoll(t, r, cl, prov, target)
	if prov.dispatches != 3 {
		t.Errorf("dispatches = %d, want 3", prov.dispatches)
	}
}

// should start the count again for a new generation, and keep counting when
// the reboot stamp of the dispatch changes.
func TestPollExecStatus_UnconfirmedCountRestarts(t *testing.T) {
	errs := make([]error, 20)
	for i := range errs {
		errs[i] = unconfirmedErr()
	}
	failedAfter := func(t *testing.T, r *VRouterConfigReconciler, cl client.Client, prov *scriptedExecProvider,
		target *vrouterv1.VRouterTarget, start int) {
		t.Helper()
		for getC1(t, cl).Status.Phase != vrouterv1.PhaseFailed && prov.dispatches < start+10 {
			dispatchAndPoll(t, r, cl, prov, target)
		}
		if n := prov.dispatches - start; n != maxUnconfirmedDispatches {
			t.Fatalf("Failed after %d dispatches, want %d", n, maxUnconfirmedDispatches)
		}
	}

	t.Run("new generation", func(t *testing.T) {
		r, cl := newFakeReconciler(t, newDaemonTestConfig())
		prov := &scriptedExecProvider{errs: errs}
		target := &vrouterv1.VRouterTarget{}
		dispatchAndPoll(t, r, cl, prov, target)
		// The spec changes while the first generation is retried.
		cur := getC1(t, cl)
		cur.Generation++ // the fake client does not count generations
		cur.Spec.Config = "interfaces { loopback lo }"
		if err := cl.Update(context.Background(), cur); err != nil {
			t.Fatalf("update spec: %v", err)
		}
		gen := getC1(t, cl).Generation
		failedAfter(t, r, cl, prov, target, 1)
		if got := getC1(t, cl); got.Status.ObservedGeneration != gen {
			t.Errorf("Failed for generation %d, want %d", got.Status.ObservedGeneration, gen)
		}
	})

	// A remote KubeVirt target stamps each dispatch with the dispatch time as
	// the handled reboot. A count keyed on that stamp would start again on
	// every dispatch and never reach the bound, so the bound must hold here.
	t.Run("reboot stamp moves on every dispatch", func(t *testing.T) {
		r, cl := newFakeReconciler(t, newDaemonTestConfig())
		clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		r.Now = func() time.Time {
			clock = clock.Add(time.Minute)
			return clock
		}
		prov := &scriptedExecProvider{errs: errs}
		target := &vrouterv1.VRouterTarget{Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
			KubeVirt: &vrouterv1.KubeVirtConfig{Kubeconfig: &vrouterv1.KubeconfigRef{}},
		}}}
		var stamps []time.Time
		for getC1(t, cl).Status.Phase != vrouterv1.PhaseFailed && prov.dispatches < 10 {
			dispatchAndPoll(t, r, cl, prov, target)
			if h := getC1(t, cl).Status.LastRebootHandledTime; h != nil {
				stamps = append(stamps, h.Time)
			}
		}
		if prov.dispatches != maxUnconfirmedDispatches {
			t.Fatalf("Failed after %d dispatches, want %d", prov.dispatches, maxUnconfirmedDispatches)
		}
		if len(stamps) < 2 || stamps[0].Equal(stamps[len(stamps)-1]) {
			t.Fatalf("reboot stamps %v; the test needs a stamp that moves", stamps)
		}
	})
}

// should remove the count when the config is Applied or deleted.
func TestPollExecStatus_UnconfirmedRecordRemoved(t *testing.T) {
	r, cl := newFakeReconciler(t, newDaemonTestConfig())
	prov := &scriptedExecProvider{errs: []error{unconfirmedErr()}}
	dispatchAndPoll(t, r, cl, prov, &vrouterv1.VRouterTarget{})
	if n := r.unconfirmed.len(); n != 1 {
		t.Fatalf("unconfirmed records = %d after one unconfirmed dispatch, want 1", n)
	}
	dispatchAndPoll(t, r, cl, prov, &vrouterv1.VRouterTarget{})
	if got := getC1(t, cl); got.Status.Phase != vrouterv1.PhaseApplied || r.unconfirmed.len() != 0 {
		t.Fatalf("phase %q, %d records; want Applied, 0", got.Status.Phase, r.unconfirmed.len())
	}

	r2, cl2 := newFakeReconciler(t, newDaemonTestConfig())
	dispatchAndPoll(t, r2, cl2, &scriptedExecProvider{errs: []error{unconfirmedErr()}}, &vrouterv1.VRouterTarget{})
	cur := getC1(t, cl2)
	cur.Finalizers = []string{vrouterv1.FinalizerName}
	if err := cl2.Update(context.Background(), cur); err != nil {
		t.Fatalf("add finalizer: %v", err)
	}
	if _, err := r2.onDelete(context.Background(), ctrl.Request{}, getC1(t, cl2)); err != nil {
		t.Fatalf("onDelete: %v", err)
	}
	if n := r2.unconfirmed.len(); n != 0 {
		t.Errorf("unconfirmed records = %d after delete, want 0", n)
	}
}

// should name the generation that the next dispatch sends when the spec
// changed while the failed apply was out.
func TestPollExecStatus_RetryMessageNamesNextGeneration(t *testing.T) {
	r, cl := newFakeReconciler(t, newDaemonTestConfig())
	unavailable := fmt.Errorf("%w: connection refused", providertypes.ErrApplyUnavailable)
	prov := &scriptedExecProvider{errs: []error{unavailable}}
	if _, err := r.dispatchOrPoll(context.Background(), getC1(t, cl), prov, &vrouterv1.VRouterTarget{}); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	cur := getC1(t, cl)
	cur.Generation++ // the fake client does not count generations
	cur.Spec.Config = "interfaces { loopback lo }"
	if err := cl.Update(context.Background(), cur); err != nil {
		t.Fatalf("update spec: %v", err)
	}
	next := getC1(t, cl)
	if _, err := r.dispatchOrPoll(context.Background(), next, prov, &vrouterv1.VRouterTarget{}); err != nil {
		t.Fatalf("poll: %v", err)
	}
	want := fmt.Sprintf("generation %d is dispatched next", next.Generation)
	if got := getC1(t, cl); !strings.Contains(got.Status.Message, want) {
		t.Errorf("message = %q, want %q", got.Status.Message, want)
	}
}

// conflictOnResultProvider writes a newer copy without the exec when its
// result is read, as an earlier reconcile that recorded the same result does.
type conflictOnResultProvider struct {
	scriptedExecProvider
	onResult func()
}

func (p *conflictOnResultProvider) GetExecStatus(ctx context.Context, pid int64) (*providertypes.ExecStatus, error) {
	p.onResult()
	return p.scriptedExecProvider.GetExecStatus(ctx, pid)
}

// should drop a final error or a retry reset when the newer copy after a
// conflict no longer shows the exec.
func TestExecErrorRecord_DroppedWhenNewerCopyShowsNoExec(t *testing.T) {
	for _, sentinel := range []error{providertypes.ErrApplyRejected, providertypes.ErrApplyUnavailable, providertypes.ErrApplyUnconfirmed} {
		t.Run(sentinel.Error(), func(t *testing.T) {
			cfg := newDaemonTestConfig()
			cfg.Status = vrouterv1.VRouterConfigStatus{Phase: vrouterv1.PhaseApplying, ExecPID: 1, ObservedGeneration: 1}
			r, cl := newFakeReconciler(t, cfg)
			prov := &conflictOnResultProvider{scriptedExecProvider: scriptedExecProvider{errs: []error{sentinel}}}
			prov.onResult = func() {
				cur := getC1(t, cl)
				cur.Status.ExecPID = 0
				cur.Status.Phase = vrouterv1.PhasePending
				cur.Status.Message = "newer"
				if err := cl.Status().Update(context.Background(), cur); err != nil {
					t.Errorf("status update: %v", err)
				}
			}
			stale := getC1(t, cl)
			_, err := r.dispatchOrPoll(context.Background(), stale, prov, &vrouterv1.VRouterTarget{})
			if !apierrors.IsConflict(err) {
				t.Fatalf("poll = %v, want a conflict", err)
			}
			got := getC1(t, cl)
			if got.Status.Phase != vrouterv1.PhasePending || got.Status.Message != "newer" || len(got.Status.Conditions) != 0 {
				t.Fatalf("status = %+v, want the newer copy unchanged", got.Status)
			}
		})
	}
}

// should remove the count when the config fails on an apply timeout or a
// too large script.
func TestUnconfirmedRecord_RemovedOnOtherFailures(t *testing.T) {
	for name, fail := range map[string]func(r *VRouterConfigReconciler, cfg *vrouterv1.VRouterConfig) error{
		"apply timeout": func(r *VRouterConfigReconciler, cfg *vrouterv1.VRouterConfig) error {
			_, err := r.failApplyTimeout(context.Background(), cfg, "apply timed out")
			return err
		},
		"too large": func(r *VRouterConfigReconciler, cfg *vrouterv1.VRouterConfig) error {
			_, err := r.failConfigTooLarge(context.Background(), cfg, nil, providertypes.ErrScriptTooLarge)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, cl := newFakeReconciler(t, newDaemonTestConfig())
			dispatchAndPoll(t, r, cl, &scriptedExecProvider{errs: []error{unconfirmedErr()}}, &vrouterv1.VRouterTarget{})
			if err := fail(r, getC1(t, cl)); err != nil {
				t.Fatalf("fail: %v", err)
			}
			if n := r.unconfirmed.len(); n != 0 {
				t.Errorf("unconfirmed records = %d, want 0", n)
			}
		})
	}
}
