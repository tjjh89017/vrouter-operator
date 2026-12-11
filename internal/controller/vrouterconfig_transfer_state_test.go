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
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider/qga"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// transferFailingProxmox is meteredProxmox in which the apply run that holds
// the guest lock, once armed, exits as a start of the transfer that found
// the rebuilt script does not match its sha256.
type transferFailingProxmox struct {
	*meteredProxmox
	armed atomic.Bool
}

func (p *transferFailingProxmox) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !p.armed.Load() || !strings.HasSuffix(r.URL.Path, "/agent/exec-status") {
		p.meteredProxmox.ServeHTTP(w, r)
		return
	}
	pid, _ := strconv.ParseInt(r.URL.Query().Get("pid"), 10, 64)
	p.scriptCountingProxmox.mu.Lock()
	holder := pid != 0 && pid == p.lockHolder
	if holder {
		p.lockHolder = 0
	}
	p.scriptCountingProxmox.mu.Unlock()
	if !holder {
		p.meteredProxmox.ServeHTTP(w, r)
		return
	}
	p.clock.step(guestCallTime)
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
		"exited": 1, "exitcode": providertypes.TransferFailedExitCode,
		"err-data": base64.StdEncoding.EncodeToString([]byte(providertypes.TransferMismatchMarker + "\n")),
	}})
}

// requireNoRetryState fails the test when c1 still holds a dispatch hold, an
// unconfirmed count or an ApplyDeferred condition, or when it is not Failed
// with reason.
func requireNoRetryState(m *simManager, reason string) {
	m.t.Helper()
	got := readC1(m.t, m.api)
	cond := findAppliedCondition(got.Status.Conditions)
	if got.Status.Phase != vrouterv1.PhaseFailed || cond == nil || cond.Reason != reason {
		m.t.Fatalf("phase %q, Applied %+v; want Failed with reason %s", got.Status.Phase, cond, reason)
	}
	if meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionApplyDeferred) != nil {
		m.t.Errorf("ApplyDeferred condition left on a Failed config")
	}
	if n := m.r.dispatchHolds.count(); n != 0 {
		m.t.Errorf("%d dispatch holds left, want 0", n)
	}
	if n := m.r.unconfirmed.len(); n != 0 {
		m.t.Errorf("%d unconfirmed counts left, want 0", n)
	}
}

// requireNoDispatchFor runs events for a minute of simulated time and fails
// the test when c1 makes another guest call that dispatches a script.
func requireNoDispatchFor(m *simManager, pve *meteredProxmox) {
	m.t.Helper()
	dispatches := len(pve.dispatchTimes())
	runs := pve.runs()
	for range 5 {
		m.event()
		m.runUntil(m.clock.Now().Add(12*time.Second), nil)
	}
	if got := len(pve.dispatchTimes()); got != dispatches || pve.runs() != runs {
		m.t.Errorf("file writes %d -> %d, script runs %d -> %d; want no dispatch of the same generation",
			dispatches, got, runs, pve.runs())
	}
}

// should end a config that waited for a busy router, and whose next run
// then reported a failed transfer, as Failed with reason TransferFailed with
// no dispatch hold, no unconfirmed count and no ApplyDeferred condition left,
// and dispatch the same generation no more.
func TestTransferFailed_LeavesNoRetryStateAndNoRedispatch(t *testing.T) {
	clock := newSimClock()
	metered := &meteredProxmox{scriptCountingProxmox: &scriptCountingProxmox{}, clock: clock}
	metered.holdGuestLock()
	pve := &transferFailingProxmox{meteredProxmox: metered}
	m := newSimManager(t, pendingConfig(), pve, clock)
	m.runUntil(clock.Now().Add(time.Minute), busyRecorded(m))
	if !busyRecorded(m)() {
		t.Fatal("no busy result recorded")
	}
	m.r.unconfirmed.add(readC1(t, m.api))
	if m.r.dispatchHolds.count() != 1 || m.r.unconfirmed.len() != 1 {
		t.Fatalf("holds %d, unconfirmed %d before the run; want 1 and 1",
			m.r.dispatchHolds.count(), m.r.unconfirmed.len())
	}
	pve.armed.Store(true)
	pve.releaseGuestLock()

	m.runUntil(m.clock.Now().Add(time.Minute), func() bool {
		return readC1(t, m.api).Status.Phase == vrouterv1.PhaseFailed
	})
	requireNoRetryState(m, reasonTransferFailed)
	requireNoDispatchFor(m, metered)
}

// should end a config that waited for a busy router, and whose next
// generation is over the transfer limit, as Failed with reason
// ConfigTooLarge with no dispatch hold, no unconfirmed count and no
// ApplyDeferred condition left, and make no guest call for it afterwards.
func TestConfigTooLarge_LeavesNoRetryStateAndNoRedispatch(t *testing.T) {
	m, pve := busyConfig(t)
	m.r.unconfirmed.add(readC1(t, m.api))
	cur := readC1(t, m.api)
	cur.Spec.Config = strings.Repeat("x", qga.MaxScriptBytes+1)
	cur.Generation = 2
	if err := m.api.Update(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	m.event()
	m.runUntil(m.clock.Now().Add(time.Minute), func() bool {
		return readC1(t, m.api).Status.Phase == vrouterv1.PhaseFailed
	})
	requireNoRetryState(m, reasonConfigTooLarge)
	if got := readC1(t, m.api).Status.ObservedGeneration; got != 2 {
		t.Errorf("observedGeneration = %d, want 2", got)
	}
	requireNoDispatchFor(m, pve)
}

// should keep the unconfirmed count of a config whose transfer failed while
// the status write of that result fails, and remove it once the write
// succeeds, as for any other final outcome.
func TestTransferFailed_UnconfirmedCountRemovedOnlyAfterTheWrite(t *testing.T) {
	r, cl := newFakeReconciler(t, lockTestConfig(vrouterv1.PhaseApplying, 42))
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
	r.unconfirmed.add(getC1(t, cl))
	prov := fakeOutputProvider{
		exitCode: providertypes.TransferFailedExitCode,
		stderr:   providertypes.TransferRebuildFailedMarker + "\n",
	}

	failWrites.Store(true)
	if _, err := r.pollExecStatus(context.Background(), getC1(t, cl), prov); err == nil {
		t.Fatal("result write succeeded, want the injected error")
	}
	if n := r.unconfirmed.len(); n != 1 {
		t.Fatalf("unconfirmed counts = %d after a failed write, want 1", n)
	}

	failWrites.Store(false)
	if _, err := r.pollExecStatus(context.Background(), getC1(t, cl), prov); err != nil {
		t.Fatalf("result write: %v", err)
	}
	if n := r.unconfirmed.len(); n != 0 {
		t.Errorf("unconfirmed counts = %d after the write, want 0", n)
	}
	if cond := findAppliedCondition(getC1(t, cl).Status.Conditions); cond == nil || cond.Reason != reasonTransferFailed {
		t.Errorf("Applied = %+v, want reason %s", cond, reasonTransferFailed)
	}
}
