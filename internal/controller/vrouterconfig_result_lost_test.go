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
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// losingProvider starts every apply, so the router loads the configuration
// each time, and reports the result of the first lose dispatches as lost, as
// a guest agent does that no longer knows the pid. Later dispatches exit 0.
type losingProvider struct {
	dispatches int
	lose       int
}

func (p *losingProvider) IsVMRunning(context.Context) (bool, error) { return true, nil }
func (p *losingProvider) CheckReady(context.Context) error          { return nil }
func (p *losingProvider) ExecScript(context.Context, string, string, bool) (int64, error) {
	p.dispatches++
	return int64(1000 + p.dispatches), nil
}
func (p *losingProvider) GetExecStatus(_ context.Context, pid int64) (*providertypes.ExecStatus, error) {
	if pid-1000 <= int64(p.lose) {
		return nil, fmt.Errorf("guest-exec-status of pid %d: %w: PID %d does not exist", pid,
			providertypes.ErrExecResultLost, pid)
	}
	return &providertypes.ExecStatus{Exited: true, Stdout: "ok"}, nil
}

// lostLoop runs the config c1 against prov on a simulated clock for up to one
// hour, waiting out every hold and requeue, until it is Failed or Applied, or
// until stop returns true. It returns the last copy.
func lostLoop(t *testing.T, r *VRouterConfigReconciler, cl client.Client, prov *losingProvider,
	target *vrouterv1.VRouterTarget, clock *time.Time, stop func(*vrouterv1.VRouterConfig) bool) *vrouterv1.VRouterConfig {
	t.Helper()
	start := *clock
	for clock.Sub(start) < time.Hour {
		cur := fetchConfig(t, cl, "c1")
		if cur.Status.Phase == vrouterv1.PhaseFailed || cur.Status.Phase == vrouterv1.PhaseApplied || stop(cur) {
			return cur
		}
		if w := r.dispatchWait(cur); w > 0 {
			*clock = clock.Add(w)
			continue
		}
		res, err := r.dispatchOrPoll(t.Context(), cur, prov, target)
		if err != nil {
			t.Fatalf("dispatchOrPoll: %v", err)
		}
		*clock = clock.Add(max(res.RequeueAfter, time.Second))
	}
	return fetchConfig(t, cl, "c1")
}

func lostResultSetup(t *testing.T) (*VRouterConfigReconciler, client.Client, *vrouterv1.VRouterTarget, *time.Time) {
	t.Helper()
	cfg := &vrouterv1.VRouterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "default", Generation: 1},
		Spec:       vrouterv1.VRouterConfigSpec{TargetRef: vrouterv1.NameRef{Name: "r1"}, Config: "set system host-name x"},
	}
	target := &vrouterv1.VRouterTarget{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "default"}}
	r, cl := newFakeReconciler(t, cfg, target)
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r.Now = func() time.Time { return clock }
	return r, cl, target, &clock
}

func never(*vrouterv1.VRouterConfig) bool { return false }

// A provider that loses every result makes three dispatches of the
// generation, and then the config is Failed with reason ResultLost and a
// message with the count and the last error. Without the bound the config
// was dispatched again every few seconds without end.
func TestLostResult_ThreeDispatchesThenFailed(t *testing.T) {
	r, cl, target, clock := lostResultSetup(t)
	prov := &losingProvider{lose: 1 << 30}
	got := lostLoop(t, r, cl, prov, target, clock, never)
	if prov.dispatches != maxLostResults {
		t.Fatalf("%d dispatches, want %d", prov.dispatches, maxLostResults)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionApplied)
	if got.Status.Phase != vrouterv1.PhaseFailed || cond == nil || cond.Reason != reasonResultLost ||
		cond.Status != metav1.ConditionFalse || got.Status.ExecPID != 0 {
		t.Fatalf("status %+v, want Failed, execPID 0 and Applied=False/%s", got.Status, reasonResultLost)
	}
	for _, want := range []string{"3 dispatches of generation 1", "PID 1003 does not exist"} {
		if !strings.Contains(got.Status.Message, want) {
			t.Fatalf("message %q, want it to contain %q", got.Status.Message, want)
		}
	}
	if r.lost.len() != 0 {
		t.Fatalf("lost count kept after Failed: %d records", r.lost.len())
	}
}

// Two lost results and then a result: Applied, and the count is gone, so the
// next lost results of a later apply start from zero.
func TestLostResult_AppliedRemovesCount(t *testing.T) {
	r, cl, target, clock := lostResultSetup(t)
	prov := &losingProvider{lose: maxLostResults - 1}
	if got := lostLoop(t, r, cl, prov, target, clock, never); got.Status.Phase != vrouterv1.PhaseApplied {
		t.Fatalf("phase %q (%s), want Applied", got.Status.Phase, got.Status.Message)
	}
	if prov.dispatches != maxLostResults || r.lost.len() != 0 {
		t.Fatalf("%d dispatches, %d lost records; want %d and 0", prov.dispatches, r.lost.len(), maxLostResults)
	}
}

// A new generation starts the count again.
func TestLostResult_NewGenerationStartsAgain(t *testing.T) {
	r, cl, target, clock := lostResultSetup(t)
	prov := &losingProvider{lose: 1 << 30}
	lostLoop(t, r, cl, prov, target, clock, func(c *vrouterv1.VRouterConfig) bool { return prov.dispatches == 2 && c.Status.ExecPID == 0 })
	cur := fetchConfig(t, cl, "c1")
	cur.Spec.Config = "set system host-name y"
	cur.Generation = 2
	if err := cl.Update(t.Context(), cur); err != nil {
		t.Fatal(err)
	}
	got := lostLoop(t, r, cl, prov, target, clock, never)
	if got.Status.Phase != vrouterv1.PhaseFailed || prov.dispatches != 2+maxLostResults {
		t.Fatalf("phase %q after %d dispatches, want Failed after %d", got.Status.Phase, prov.dispatches, 2+maxLostResults)
	}
}

// A target reboot recorded after the last dispatch explains a lost result:
// the reboot-forced dispatch starts the count again, so reboots during
// applies do not end in Failed for a healthy router.
func TestLostResult_RebootStartsAgain(t *testing.T) {
	r, cl, target, clock := lostResultSetup(t)
	prov := &losingProvider{lose: 1 << 30}
	lostLoop(t, r, cl, prov, target, clock, func(c *vrouterv1.VRouterConfig) bool { return prov.dispatches == 2 && c.Status.ExecPID == 0 })
	reboot := metav1.NewTime(clock.Add(time.Second))
	target.Status.LastRebootTime = &reboot
	*clock = clock.Add(2 * time.Second)
	got := lostLoop(t, r, cl, prov, target, clock, never)
	if got.Status.Phase != vrouterv1.PhaseFailed || prov.dispatches != 2+maxLostResults {
		t.Fatalf("phase %q after %d dispatches, want Failed after %d", got.Status.Phase, prov.dispatches, 2+maxLostResults)
	}
}

// A lost result whose reset write is rejected is not counted: the next
// reconcile sees the same pid on a newer copy and counts it then. So a
// stale copy that shows a pid whose result was already recorded adds
// nothing.
func TestLostResult_RejectedResetIsNotCounted(t *testing.T) {
	r, cl, target, _ := lostResultSetup(t)
	prov := &losingProvider{lose: 1 << 30}
	if _, err := r.dispatchOrPoll(t.Context(), fetchConfig(t, cl, "c1"), prov, target); err != nil {
		t.Fatal(err)
	}
	inner := r.Client
	r.Client = interceptor.NewClient(cl.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return apierrors.NewConflict(schema.GroupResource{Resource: "vrouterconfigs"}, "c1", errors.New("modified"))
		},
	})
	for i := 0; i < 5; i++ {
		if _, err := r.pollExecStatus(t.Context(), fetchConfig(t, cl, "c1"), prov); !apierrors.IsConflict(err) {
			t.Fatalf("poll %d = %v, want the conflict of the reset", i, err)
		}
	}
	r.Client = inner
	if n := r.lost.count(fetchConfig(t, cl, "c1")); n != 0 {
		t.Fatalf("lost count %d after rejected resets, want 0", n)
	}
}

// The delete of the config removes its count.
func TestLostResult_DeleteRemovesCount(t *testing.T) {
	r, cl, target, clock := lostResultSetup(t)
	prov := &losingProvider{lose: 1 << 30}
	lostLoop(t, r, cl, prov, target, clock, func(c *vrouterv1.VRouterConfig) bool { return prov.dispatches == 2 && c.Status.ExecPID == 0 })
	if r.lost.len() != 1 {
		t.Fatalf("%d lost records, want 1", r.lost.len())
	}
	cur := fetchConfig(t, cl, "c1")
	if _, err := r.onDelete(t.Context(), ctrl.Request{}, cur); err != nil {
		t.Fatal(err)
	}
	if r.lost.len() != 0 {
		t.Fatalf("%d lost records after the delete, want 0", r.lost.len())
	}
}

// A Proxmox guest reboots during each apply, and the target records each
// reboot only after the next dispatch. Each lost result has a reboot after
// the start of its exec as its cause, so the count starts again at each
// poll, and the healthy router never ends in Failed.
func TestLostResult_LateRecordedRebootStartsAgain(t *testing.T) {
	r, cl, target, clock := lostResultSetup(t)
	target.Spec.Provider.Type = vrouterv1.ProviderProxmox
	prov := &losingProvider{lose: 1 << 30}
	var pending *metav1.Time
	for i := 0; i < 50; i++ {
		cur := fetchConfig(t, cl, "c1")
		if cur.Status.Phase == vrouterv1.PhaseFailed {
			t.Fatalf("Failed after %d dispatches: %s", prov.dispatches, cur.Status.Message)
		}
		if w := r.dispatchWait(cur); w > 0 {
			*clock = clock.Add(w)
			continue
		}
		wasIdle := cur.Status.ExecPID == 0
		res, err := r.dispatchOrPoll(t.Context(), cur, prov, target)
		if err != nil {
			t.Fatal(err)
		}
		if wasIdle && fetchConfig(t, cl, "c1").Status.ExecPID != 0 {
			if pending != nil {
				target.Status.LastRebootTime = pending
			}
			rt := metav1.NewTime(clock.Add(500 * time.Millisecond))
			pending = &rt
		}
		*clock = clock.Add(max(res.RequeueAfter, time.Second))
	}
	if prov.dispatches <= maxLostResults {
		t.Fatalf("%d dispatches, want more than %d", prov.dispatches, maxLostResults)
	}
}

// A reboot recorded before the lost execs started explains none of them: the
// bound still ends the generation in Failed.
func TestLostResult_EarlierRebootDoesNotStartAgain(t *testing.T) {
	r, cl, target, clock := lostResultSetup(t)
	target.Spec.Provider.Type = vrouterv1.ProviderProxmox
	earlier := metav1.NewTime(clock.Add(-time.Hour))
	target.Status.LastRebootTime = &earlier
	prov := &losingProvider{lose: 1 << 30}
	got := lostLoop(t, r, cl, prov, target, clock, never)
	if prov.dispatches != maxLostResults || got.Status.Phase != vrouterv1.PhaseFailed {
		t.Fatalf("%d dispatches, phase %s; want %d and Failed", prov.dispatches, got.Status.Phase, maxLostResults)
	}
}
