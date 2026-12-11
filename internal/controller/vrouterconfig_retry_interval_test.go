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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// guestCallTime is the simulated duration of one Proxmox API call. With it,
// one busy dispatch and its poll take about 0.7 s, the rate measured on a
// real router while another apply run held the guest lock.
const guestCallTime = 40 * time.Millisecond

// simClock is the clock of a simulated manager run. Only the simulation
// moves it.
type simClock struct {
	mu sync.Mutex
	t  time.Time
}

func newSimClock() *simClock { return &simClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }

func (c *simClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *simClock) step(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func (c *simClock) advanceTo(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t.After(c.t) {
		c.t = t
	}
}

// meteredProxmox is the Proxmox API of scriptCountingProxmox, in which every
// call takes guestCallTime on the simulated clock. It records the time of
// each dispatch (one file write of an apply script) and counts every call.
// While scriptRunning is set, the apply script that holds the guest lock
// does not exit.
type meteredProxmox struct {
	*scriptCountingProxmox
	clock *simClock

	mu            sync.Mutex
	calls         int
	dispatches    []time.Time
	applyPolls    int
	scriptRunning bool
	scriptFails   bool
	// onPing runs at the next guest agent ping, the start of a readiness
	// check, and is then cleared.
	onPing func()
}

func (m *meteredProxmox) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.clock.step(guestCallTime)
	m.mu.Lock()
	m.calls++
	if strings.HasSuffix(r.URL.Path, "/agent/file-write") {
		m.dispatches = append(m.dispatches, m.clock.Now())
	}
	var ping func()
	if strings.HasSuffix(r.URL.Path, "/agent/ping") {
		ping, m.onPing = m.onPing, nil
	}
	if ping != nil {
		m.mu.Unlock()
		ping()
		m.mu.Lock()
	}
	var reply map[string]any
	if strings.HasSuffix(r.URL.Path, "/agent/exec-status") {
		pid, _ := strconv.ParseInt(r.URL.Query().Get("pid"), 10, 64)
		m.scriptCountingProxmox.mu.Lock()
		if pid != 0 && pid == m.lockHolder {
			m.applyPolls++
			switch {
			case m.scriptRunning:
				reply = map[string]any{"exited": 0}
			case m.scriptFails:
				m.lockHolder = 0
				reply = map[string]any{"exited": 1, "exitcode": 1}
			}
		}
		m.scriptCountingProxmox.mu.Unlock()
	}
	m.mu.Unlock()
	if reply != nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": reply})
		return
	}
	m.scriptCountingProxmox.ServeHTTP(w, r)
}

func (m *meteredProxmox) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

func (m *meteredProxmox) dispatchTimes() []time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.dispatches)
}

// holdGuestLock makes another apply run hold the guest lock on the router
// until releaseGuestLock.
func (m *meteredProxmox) holdGuestLock() {
	m.scriptCountingProxmox.mu.Lock()
	defer m.scriptCountingProxmox.mu.Unlock()
	m.lockHolder = 999
}

func (m *meteredProxmox) releaseGuestLock() {
	m.scriptCountingProxmox.mu.Lock()
	defer m.scriptCountingProxmox.mu.Unlock()
	m.lockHolder = 0
}

// simManager drives Reconcile the way the manager does: a write to the
// config queues it again at once, and a RequeueAfter queues it after the
// simulated delay. A reconcile error queues it after the first step of the
// rate limiter. Like the delaying work queue, it keeps one delayed add per
// object: a new one replaces it only when it is earlier.
type simManager struct {
	t       *testing.T
	r       *VRouterConfigReconciler
	api     client.Client
	clock   *simClock
	req     ctrl.Request
	queued  bool
	waiting *time.Time
	lastRV  string
	runs    int
	// errs counts the reconciles that returned an error, and writes the
	// reconciles that wrote the config.
	errs   int
	writes int
	// maxRequeue is the longest RequeueAfter a reconcile asked for.
	maxRequeue time.Duration
	// target, when set, is the VRouterTarget controller of r1, polled on a
	// queue of its own as the manager does; targetAt is its next poll and
	// targetRV the last resourceVersion of r1 it saw.
	target   *VRouterTargetReconciler
	targetAt *time.Time
	targetRV string
	// onTargetPoll, when set, runs after each poll of r1.
	onTargetPoll func()
	// setSender, when set, is told which controller runs next: "config" or
	// "target".
	setSender func(string)
}

// addAfter queues the config after d, as the delaying work queue does.
func (m *simManager) addAfter(d time.Duration) {
	at := m.clock.Now().Add(d)
	if m.waiting == nil || at.Before(*m.waiting) {
		m.waiting = &at
	}
}

func newSimManager(t *testing.T, cfg *vrouterv1.VRouterConfig, handler http.Handler, clock *simClock) *simManager {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := vrouterv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	api := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&vrouterv1.VRouterConfig{}, &vrouterv1.VRouterTarget{}).
		WithObjects(append([]client.Object{cfg}, proxmoxTargetObjects(srv.URL)...)...).Build()
	r := &VRouterConfigReconciler{Client: api, Scheme: scheme, Now: clock.Now}
	return &simManager{
		t: t, r: r, api: api, clock: clock,
		req:    ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cfg)},
		queued: true,
	}
}

// event queues the config at once, as a watch event does.
func (m *simManager) event() { m.queued = true }

// reconcileOnce runs one reconcile now and queues what it asks for.
func (m *simManager) reconcileOnce() ctrl.Result {
	m.t.Helper()
	m.queued = false
	m.runs++
	if m.runs > 10000 {
		m.t.Fatal("more than 10000 reconciles: the simulation does not settle")
	}
	if m.setSender != nil {
		m.setSender("config")
	}
	res, err := m.r.Reconcile(m.t.Context(), m.req)
	m.clock.step(time.Millisecond)
	switch {
	case err != nil:
		m.errs++
		m.addAfter(5 * time.Millisecond)
	case res.RequeueAfter > 0:
		m.maxRequeue = max(m.maxRequeue, res.RequeueAfter)
		m.addAfter(res.RequeueAfter)
	}
	var cur vrouterv1.VRouterConfig
	if err := m.api.Get(m.t.Context(), m.req.NamespacedName, &cur); apierrors.IsNotFound(err) {
		return res
	} else if err != nil {
		m.t.Fatal(err)
	}
	if rv := cur.ResourceVersion; rv != m.lastRV {
		if m.lastRV != "" {
			m.queued = true
			m.writes++
		}
		m.lastRV = rv
	}
	return res
}

// pollTarget runs one poll of r1 now and queues the next one. A write to
// r1 queues c1, as the watch of the config controller on its target does.
func (m *simManager) pollTarget() {
	m.t.Helper()
	m.targetAt = nil
	key := client.ObjectKey{Namespace: "default", Name: "r1"}
	if m.setSender != nil {
		m.setSender("target")
	}
	res, err := m.target.Reconcile(m.t.Context(), ctrl.Request{NamespacedName: key})
	m.clock.step(time.Millisecond)
	next := res.RequeueAfter
	if err != nil {
		m.errs++
		next = 5 * time.Millisecond
	}
	if next > 0 {
		at := m.clock.Now().Add(next)
		m.targetAt = &at
	}
	var target vrouterv1.VRouterTarget
	if err := m.api.Get(m.t.Context(), key, &target); err != nil {
		m.t.Fatal(err)
	}
	if target.ResourceVersion != m.targetRV {
		if m.targetRV != "" {
			m.queued = true
		}
		m.targetRV = target.ResourceVersion
	}
	if m.onTargetPoll != nil {
		m.onTargetPoll()
	}
}

// runUntil runs reconciles until the simulated clock reaches end, or until
// done reports true after a reconcile.
func (m *simManager) runUntil(end time.Time, done func() bool) {
	m.t.Helper()
	if m.lastRV == "" {
		m.lastRV = readC1(m.t, m.api).ResourceVersion
	}
	for {
		if m.targetAt != nil && !m.targetAt.After(m.clock.Now()) {
			if m.clock.Now().After(end) {
				return
			}
			m.pollTarget()
			if done != nil && done() {
				return
			}
			continue
		}
		if !m.queued {
			next := m.waiting
			if m.targetAt != nil && (next == nil || m.targetAt.Before(*next)) {
				next = m.targetAt
			}
			if next == nil {
				return
			}
			if next.After(end) {
				m.clock.advanceTo(end)
				return
			}
			m.clock.advanceTo(*next)
			if m.waiting != nil && !m.waiting.After(m.clock.Now()) {
				m.waiting = nil
				m.queued = true
			}
			continue
		}
		if m.clock.Now().After(end) {
			return
		}
		m.reconcileOnce()
		if done != nil && done() {
			return
		}
	}
}

// pendingConfig is generation 1 of c1, not yet dispatched. It is created 10
// seconds after conflictEpoch, so conflictConfig("a", 0) is older.
func pendingConfig() *vrouterv1.VRouterConfig {
	cfg := lockTestConfig(vrouterv1.PhasePending, 0)
	cfg.Status.ObservedGeneration = 0
	cfg.CreationTimestamp = metav1.NewTime(conflictEpoch.Add(10 * time.Second))
	return cfg
}

// busyRecorded reports whether the status of c1 shows a busy result.
func busyRecorded(m *simManager) func() bool {
	return func() bool {
		got := readC1(m.t, m.api)
		return got.Status.ExecPID == 0 && got.Status.Phase == vrouterv1.PhasePending &&
			meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionApplyDeferred) != nil
	}
}

// Another apply run holds the guest lock for the whole span. Each dispatch
// of the config exits busy, and the status write of each record queues the
// config again at once. The dispatches must still be at least one retry
// interval apart.
func TestBusyRouter_DispatchesAtMostOncePerRetryInterval(t *testing.T) {
	clock := newSimClock()
	pve := &meteredProxmox{scriptCountingProxmox: &scriptCountingProxmox{}, clock: clock}
	pve.holdGuestLock()
	m := newSimManager(t, pendingConfig(), pve, clock)

	start := clock.Now()
	span := 11 * time.Second
	m.runUntil(start.Add(span), nil)

	times := pve.dispatchTimes()
	t.Logf("%d busy dispatches in %s, %d reconciles", len(times), span, m.runs)
	if limit := int(span/applyRetryInterval) + 1; len(times) > limit {
		t.Fatalf("%d dispatches in %s, want at most %d (one per %s)", len(times), span, limit, applyRetryInterval)
	}
	for i := 1; i < len(times); i++ {
		if gap := times[i].Sub(times[i-1]); gap < applyRetryInterval {
			t.Fatalf("dispatch %d came %s after dispatch %d, want at least %s", i+1, gap, i, applyRetryInterval)
		}
	}
	if len(times) < 3 {
		t.Fatalf("%d dispatches in %s, want at least 3: the config must keep retrying", len(times), span)
	}
}

// count returns the number of holds.
func (h *dispatchHolds) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.holds)
}

// heldUntil returns the time until which the dispatch of c1 is held.
func (m *simManager) heldUntil() time.Time {
	m.t.Helper()
	m.r.dispatchHolds.mu.Lock()
	defer m.r.dispatchHolds.mu.Unlock()
	held, ok := m.r.dispatchHolds.holds[m.req.NamespacedName]
	if !ok {
		m.t.Fatal("c1 has no dispatch hold")
	}
	return held.notBefore
}

// busyConfig runs a simulation until the first busy result of generation 1
// is recorded.
func busyConfig(t *testing.T) (*simManager, *meteredProxmox) {
	t.Helper()
	clock := newSimClock()
	pve := &meteredProxmox{scriptCountingProxmox: &scriptCountingProxmox{}, clock: clock}
	pve.holdGuestLock()
	m := newSimManager(t, pendingConfig(), pve, clock)
	m.runUntil(clock.Now().Add(time.Minute), busyRecorded(m))
	if !busyRecorded(m)() {
		t.Fatal("no busy result recorded")
	}
	return m, pve
}

// The status write of the busy record, or a write to the target, starts a
// reconcile before the retry interval has passed. That reconcile makes no
// provider call and no write, and asks to be queued again at the end of the
// interval.
func TestBusyRouter_EarlyEventMakesNoProviderCall(t *testing.T) {
	m, pve := busyConfig(t)
	if !m.queued {
		t.Fatal("the busy record did not queue the config again")
	}
	calls, rv := pve.callCount(), readC1(t, m.api).ResourceVersion

	due := make([]time.Time, 0, 2)
	for range 2 {
		res := m.reconcileOnce()
		if res.RequeueAfter <= 0 || res.RequeueAfter > applyRetryInterval {
			t.Fatalf("early reconcile asks for RequeueAfter %s, want the rest of the %s interval", res.RequeueAfter, applyRetryInterval)
		}
		due = append(due, m.clock.Now().Add(res.RequeueAfter))
		m.clock.step(time.Second)
		m.event()
	}
	if n := pve.callCount() - calls; n != 0 {
		t.Fatalf("early reconciles made %d provider calls, want 0", n)
	}
	if got := readC1(t, m.api).ResourceVersion; got != rv {
		t.Fatalf("early reconciles wrote the config (resourceVersion %s to %s), want no write", rv, got)
	}
	if !due[0].Equal(due[1]) {
		t.Fatalf("early reconciles asked to run again at %s and %s, want the same end of the interval", due[0], due[1])
	}
}

// The other apply run ends one second into the retry interval, and an event
// queues the config at once. The config is dispatched at the end of the
// interval, not before and not much later, and is applied.
func TestBusyRouter_AppliesAtNextAllowedTimeOnceFree(t *testing.T) {
	m, pve := busyConfig(t)
	notBefore := m.heldUntil()
	before := len(pve.dispatchTimes())

	m.clock.step(time.Second)
	pve.releaseGuestLock()
	m.event()
	m.runUntil(notBefore.Add(10*time.Second), func() bool {
		return readC1(t, m.api).Status.Phase == vrouterv1.PhaseApplied
	})

	times := pve.dispatchTimes()[before:]
	if len(times) != 1 {
		t.Fatalf("%d dispatches after the router became free, want 1", len(times))
	}
	if times[0].Before(notBefore) || times[0].After(notBefore.Add(time.Second)) {
		t.Fatalf("dispatched at %s, want at the end of the retry interval %s", times[0], notBefore)
	}
	got := readC1(t, m.api)
	if got.Status.Phase != vrouterv1.PhaseApplied || pve.runs() != 1 ||
		meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionApplyDeferred) != nil {
		t.Fatalf("final = phase %q, %d loads, conditions %+v; want Applied, 1, no ApplyDeferred",
			got.Status.Phase, pve.runs(), got.Status.Conditions)
	}
}

// bumpSimSpec writes generation 2 of c1 and queues it, as the watch event of
// the spec change does.
func bumpSimSpec(m *simManager) {
	cur := readC1(m.t, m.api)
	cur.Spec.Config = "generation-2"
	// The fake client does not bump the generation on a spec change.
	cur.Generation = 2
	if err := m.api.Update(context.Background(), cur); err != nil {
		m.t.Fatal(err)
	}
	m.event()
}

// A spec change while the config waits after a busy result is dispatched at
// once: the wait belongs to the generation that found the router busy.
func TestBusyRouter_NewGenerationIsDispatchedWithoutWait(t *testing.T) {
	m, pve := busyConfig(t)
	notBefore := m.heldUntil()
	before := len(pve.dispatchTimes())

	m.clock.step(500 * time.Millisecond)
	pve.releaseGuestLock()
	bumpSimSpec(m)
	m.runUntil(notBefore.Add(10*time.Second), func() bool {
		got := readC1(t, m.api)
		return got.Status.Phase == vrouterv1.PhaseApplied && got.Status.ObservedGeneration == 2
	})

	times := pve.dispatchTimes()[before:]
	if len(times) != 1 || !times[0].Before(notBefore) {
		t.Fatalf("dispatches of generation 2 at %v, want 1 before the end %s of the old interval", times, notBefore)
	}
	if got := readC1(t, m.api); got.Status.Phase != vrouterv1.PhaseApplied || got.Status.ObservedGeneration != 2 ||
		pve.runs() != 1 {
		t.Fatalf("final = phase %q, observedGeneration %d, %d loads; want Applied, 2, 1",
			got.Status.Phase, got.Status.ObservedGeneration, pve.runs())
	}
	if n := m.r.dispatchHolds.count(); n != 0 {
		t.Fatalf("%d dispatch holds left after Applied, want 0", n)
	}
}

// A spec change while the router is still busy is dispatched at once, finds
// the router busy, and then waits a full retry interval of its own.
func TestBusyRouter_NewGenerationStillBusyWaitsItsOwnInterval(t *testing.T) {
	m, pve := busyConfig(t)
	notBefore := m.heldUntil()
	before := len(pve.dispatchTimes())

	m.clock.step(500 * time.Millisecond)
	bumpSimSpec(m)
	m.runUntil(notBefore.Add(10*time.Second), nil)

	times := pve.dispatchTimes()[before:]
	if len(times) < 2 || !times[0].Before(notBefore) {
		t.Fatalf("dispatches after the spec change at %v, want the first before %s and more after it", times, notBefore)
	}
	for i := 1; i < len(times); i++ {
		if gap := times[i].Sub(times[i-1]); gap < applyRetryInterval {
			t.Fatalf("dispatch %d of generation 2 came %s after the one before, want at least %s", i+1, gap, applyRetryInterval)
		}
	}
	if got := readC1(t, m.api); got.Status.ObservedGeneration != 2 {
		t.Fatalf("observedGeneration = %d, want 2", got.Status.ObservedGeneration)
	}
}

// The hold of a busy config is removed when the config is Applied, Failed,
// being deleted, or gone, so that the holds cannot grow without bound.
func TestDispatchHold_RemovedWhenNoRetryIsPending(t *testing.T) {
	waitForPhase := func(m *simManager, phase string) {
		m.t.Helper()
		m.runUntil(m.clock.Now().Add(time.Minute), func() bool {
			return readC1(m.t, m.api).Status.Phase == phase
		})
		if got := readC1(m.t, m.api).Status.Phase; got != phase {
			m.t.Fatalf("phase = %q, want %q", got, phase)
		}
	}
	cases := map[string]func(m *simManager, pve *meteredProxmox){
		"Applied": func(m *simManager, pve *meteredProxmox) {
			pve.releaseGuestLock()
			waitForPhase(m, vrouterv1.PhaseApplied)
		},
		"Failed": func(m *simManager, pve *meteredProxmox) {
			pve.mu.Lock()
			pve.scriptFails = true
			pve.mu.Unlock()
			pve.releaseGuestLock()
			waitForPhase(m, vrouterv1.PhaseFailed)
		},
		"deleted": func(m *simManager, _ *meteredProxmox) {
			if err := m.api.Delete(context.Background(), readC1(m.t, m.api)); err != nil {
				m.t.Fatal(err)
			}
			m.reconcileOnce()
		},
		"gone": func(m *simManager, _ *meteredProxmox) {
			cur := readC1(m.t, m.api)
			cur.Finalizers = nil
			if err := m.api.Update(context.Background(), cur); err != nil {
				m.t.Fatal(err)
			}
			if err := m.api.Delete(context.Background(), cur); err != nil {
				m.t.Fatal(err)
			}
			if _, err := m.r.Reconcile(m.t.Context(), m.req); err != nil {
				m.t.Fatal(err)
			}
		},
	}
	for name, end := range cases {
		t.Run(name, func(t *testing.T) {
			m, pve := busyConfig(t)
			if n := m.r.dispatchHolds.count(); n != 1 {
				t.Fatalf("%d dispatch holds after a busy result, want 1", n)
			}
			end(m, pve)
			if n := m.r.dispatchHolds.count(); n != 0 {
				t.Fatalf("%d dispatch holds left, want 0", n)
			}
		})
	}
}

// A lost result resets the config to Pending. Its status write queues the
// config again at once; the next dispatch still waits for the retry
// interval, so a provider that loses every result is not dispatched again
// without a pause.
func TestLostResult_HoldsNextDispatchForRetryInterval(t *testing.T) {
	cfg := lockTestConfig(vrouterv1.PhaseApplying, 7)
	r, api := newFakeReconciler(t, cfg)
	clock := newSimClock()
	r.Now = clock.Now

	if _, err := r.checkReadyAndDispatch(t.Context(), readC1(t, api), fakeLostProvider{}, &vrouterv1.VRouterTarget{}); err != nil {
		t.Fatalf("poll of the lost result: %v", err)
	}
	got := readC1(t, api)
	if got.Status.ExecPID != 0 || got.Status.Phase != vrouterv1.PhasePending {
		t.Fatalf("status = execPID %d, phase %q; want 0, Pending", got.Status.ExecPID, got.Status.Phase)
	}
	if wait := r.dispatchWait(got); wait != applyRetryInterval {
		t.Fatalf("dispatch wait after a lost result = %s, want %s", wait, applyRetryInterval)
	}
	clock.step(applyRetryInterval)
	if wait := r.dispatchWait(got); wait != 0 {
		t.Fatalf("dispatch wait after the retry interval = %s, want 0", wait)
	}
}

// A running apply script is polled once right after the dispatch (the
// dispatch record queues the config) and then once per poll interval: no
// write of a poll queues another poll.
func TestRunningScript_PolledOncePerPollInterval(t *testing.T) {
	clock := newSimClock()
	pve := &meteredProxmox{scriptCountingProxmox: &scriptCountingProxmox{}, clock: clock, scriptRunning: true}
	m := newSimManager(t, pendingConfig(), pve, clock)
	span := 30 * time.Second
	m.runUntil(clock.Now().Add(span), nil)

	pve.mu.Lock()
	polls := pve.applyPolls
	pve.mu.Unlock()
	t.Logf("%d polls of the running script in %s, %d reconciles", polls, span, m.runs)
	if limit := int(span/execPollInterval) + 2; polls > limit {
		t.Fatalf("%d polls in %s, want at most %d", polls, span, limit)
	}
	if n := len(pve.dispatchTimes()); n != 1 {
		t.Fatalf("%d dispatches, want 1", n)
	}
}

// meteredNotReady is notReadyProxmox, in which every call takes
// guestCallTime on the simulated clock. It counts the guest agent pings.
type meteredNotReady struct {
	clock *simClock
	mu    sync.Mutex
	pings int
}

func (m *meteredNotReady) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.clock.step(guestCallTime)
	if strings.HasSuffix(r.URL.Path, "/agent/ping") {
		m.mu.Lock()
		m.pings++
		m.mu.Unlock()
	}
	notReadyProxmox{}.ServeHTTP(w, r)
}

// An Applied config whose router stops answering is reset to Pending once.
// That status write queues one early readiness check; after it, the router
// is checked once per not-ready requeue.
func TestRouterNotReady_CheckedOncePerRequeue(t *testing.T) {
	clock := newSimClock()
	pve := &meteredNotReady{clock: clock}
	m := newSimManager(t, lockTestConfig(vrouterv1.PhaseApplied, 0), pve, clock)
	span := 30 * time.Second
	m.runUntil(clock.Now().Add(span), nil)

	pve.mu.Lock()
	pings := pve.pings
	pve.mu.Unlock()
	t.Logf("%d readiness checks in %s, %d reconciles", pings, span, m.runs)
	if limit := int(span/(10*time.Second)) + 2; pings > limit {
		t.Fatalf("%d readiness checks in %s, want at most %d", pings, span, limit)
	}
	if got := readC1(t, m.api); got.Status.Phase != vrouterv1.PhasePending {
		t.Fatalf("phase = %q, want Pending", got.Status.Phase)
	}
}

// A config that waits after a busy result loses its target to an older
// config. The conflict is recorded, the reconcile makes no call to the
// router, and the hold is removed: the config is not dispatched while the
// other config is the active one.
func TestDispatchHold_TargetConflictDuringWaitRemovesHold(t *testing.T) {
	m, pve := busyConfig(t)
	calls := pve.callCount()

	m.clock.step(500 * time.Millisecond)
	if err := m.api.Create(context.Background(), conflictConfig("a", 0)); err != nil {
		t.Fatal(err)
	}
	m.event()
	m.reconcileOnce()

	if n := pve.callCount() - calls; n != 0 {
		t.Fatalf("the reconcile that found the conflict made %d provider calls, want 0", n)
	}
	expectTargetConflict(t, readC1(t, m.api), "a")
	if n := m.r.dispatchHolds.count(); n != 0 {
		t.Fatalf("%d dispatch holds left after the target conflict, want 0", n)
	}
}

// A config that waits after a busy result leaves the retry without Applied,
// Failed or a conflict: here its target is deleted. The reconcile at the end
// of the wait removes the hold, so holds cannot pile up.
func TestDispatchHold_RemovedAtEndOfWaitWhenTargetIsGone(t *testing.T) {
	m, _ := busyConfig(t)
	notBefore := m.heldUntil()
	target := &vrouterv1.VRouterTarget{}
	if err := m.api.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "r1"}, target); err != nil {
		t.Fatal(err)
	}
	if err := m.api.Delete(context.Background(), target); err != nil {
		t.Fatal(err)
	}

	m.runUntil(notBefore.Add(time.Second), nil)
	if n := m.r.dispatchHolds.count(); n != 0 {
		t.Fatalf("%d dispatch holds left after the wait ended, want 0", n)
	}
}

// remaining removes a hold that has passed and a hold for an older
// generation, and keeps a hold that still holds.
func TestDispatchHolds_RemainingRemovesHoldsThatNoLongerHold(t *testing.T) {
	key := client.ObjectKey{Namespace: "default", Name: "c1"}
	now := conflictEpoch
	cases := map[string]struct {
		generation int64
		at         time.Time
		wantWait   time.Duration
		wantKept   bool
	}{
		"waiting":          {generation: 1, at: now, wantWait: applyRetryInterval, wantKept: true},
		"passed":           {generation: 1, at: now.Add(applyRetryInterval), wantWait: 0, wantKept: false},
		"newer generation": {generation: 2, at: now, wantWait: 0, wantKept: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var h dispatchHolds
			h.hold(key, 1, now.Add(applyRetryInterval))
			if got := h.remaining(key, tc.generation, tc.at); got != tc.wantWait {
				t.Fatalf("remaining = %s, want %s", got, tc.wantWait)
			}
			if kept := h.count() == 1; kept != tc.wantKept {
				t.Fatalf("hold kept = %t, want %t", kept, tc.wantKept)
			}
		})
	}
}

// A younger config that ran on the router makes the active config apply
// again (requestReapply resets its observedGeneration) while the active
// config waits after a busy result. The active config is dispatched at the
// end of its wait: not at once, and not never.
func TestDispatchHold_ReapplyRequestWaitsRestOfInterval(t *testing.T) {
	m, pve := busyConfig(t)
	notBefore := m.heldUntil()
	before := len(pve.dispatchTimes())

	m.clock.step(500 * time.Millisecond)
	pve.releaseGuestLock()
	if err := m.r.requestReapply(context.Background(), readC1(t, m.api)); err != nil {
		t.Fatal(err)
	}
	m.event()
	m.runUntil(notBefore.Add(10*time.Second), func() bool {
		return readC1(t, m.api).Status.Phase == vrouterv1.PhaseApplied
	})

	times := pve.dispatchTimes()[before:]
	if len(times) != 1 {
		t.Fatalf("%d dispatches after the request to apply again, want 1", len(times))
	}
	if times[0].Before(notBefore) || times[0].After(notBefore.Add(time.Second)) {
		t.Fatalf("dispatched at %s, want at the end of the wait %s", times[0], notBefore)
	}
	if got := readC1(t, m.api); got.Status.Phase != vrouterv1.PhaseApplied || got.Status.ObservedGeneration != 1 {
		t.Fatalf("final = phase %q, observedGeneration %d; want Applied, 1", got.Status.Phase, got.Status.ObservedGeneration)
	}
}

// The wait ends, and an older config of the same target reaches the cache
// during the readiness check before the dispatch. The check just before the
// dispatch still stops it: no script is written, the conflict is recorded,
// and the hold is removed.
func TestDispatchHold_LateConflictStillStopsDispatchAfterWait(t *testing.T) {
	m, pve := busyConfig(t)
	notBefore := m.heldUntil()
	before := len(pve.dispatchTimes())
	pve.releaseGuestLock()
	pve.mu.Lock()
	pve.onPing = func() {
		if err := m.api.Create(context.Background(), conflictConfig("a", 0)); err != nil {
			t.Error(err)
		}
	}
	pve.mu.Unlock()

	m.runUntil(notBefore.Add(5*time.Second), nil)
	if n := len(pve.dispatchTimes()) - before; n != 0 {
		t.Fatalf("%d dispatches after the older config arrived, want 0", n)
	}
	if n := pve.runs(); n != 0 {
		t.Fatalf("apply script loaded %d times, want 0", n)
	}
	expectTargetConflict(t, readC1(t, m.api), "a")
	if n := m.r.dispatchHolds.count(); n != 0 {
		t.Fatalf("%d dispatch holds left, want 0", n)
	}
}

// A config that waits after a busy result shows Applied before the wait ends:
// another run of the same generation, dispatched from a stale cached copy,
// recorded its result. The hold is removed at once, so an Applied config is
// not held.
func TestDispatchHold_RemovedWhenAppliedDuringWait(t *testing.T) {
	m, pve := busyConfig(t)
	calls := pve.callCount()

	m.clock.step(500 * time.Millisecond)
	cur := readC1(t, m.api)
	cur.Status.Phase = vrouterv1.PhaseApplied
	cur.Status.ObservedGeneration = cur.Generation
	if err := m.api.Status().Update(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	m.event()
	m.reconcileOnce()
	if n := m.r.dispatchHolds.count(); n != 0 {
		t.Fatalf("%d dispatch holds left for an Applied config, want 0", n)
	}
	if n := pve.callCount() - calls; n == 0 {
		t.Fatal("the Applied config made no provider call, want its readiness check")
	}
}
