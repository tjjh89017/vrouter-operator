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
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider/endpoint"
)

// simRequestTimeout is the Proxmox request timeout of the gated simulations.
// A request to a silent API costs this much real time; the simulated clock
// does not move.
const simRequestTimeout = 100 * time.Millisecond

// outage puts a Proxmox API out of service: while down, it accepts each
// request and never answers, like a host that hangs, and counts the
// requests that reached it by the controller that sent them.
type outage struct {
	next http.Handler
	down atomic.Bool
	// only limits the outage to the requests it matches; nil means every
	// request.
	only func(*http.Request) bool
	// sender names the controller whose reconcile runs; the simulations
	// set it.
	sender atomic.Value
	mu     sync.Mutex
	hits   map[string]int
	// stop ends the wait of the requests held by the outage; release
	// closes it.
	stop     chan struct{}
	stopOnce sync.Once
}

// stopped returns the channel that release closes.
func (o *outage) stopped() chan struct{} {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.stop == nil {
		o.stop = make(chan struct{})
	}
	return o.stop
}

// release ends the wait of every request that the outage holds, so the
// server can close.
func (o *outage) release() {
	stop := o.stopped()
	o.stopOnce.Do(func() { close(stop) })
}

func (o *outage) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !o.down.Load() || (o.only != nil && !o.only(r)) {
		o.next.ServeHTTP(w, r)
		return
	}
	sender, _ := o.sender.Load().(string)
	o.mu.Lock()
	if o.hits == nil {
		o.hits = map[string]int{}
	}
	o.hits[sender]++
	o.mu.Unlock()
	waitUntilGone(r, o.stopped())
}

// requests returns the count of requests that reached the API while down.
func (o *outage) requests() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for _, c := range o.hits {
		n += c
	}
	return n
}

// requestsBy returns the count of requests that the controller sender sent
// to the API while down.
func (o *outage) requestsBy(sender string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.hits[sender]
}

// gatedSim is a simulated manager run of c1 and of the poll of its target
// r1 against a Proxmox API that can go down, with the endpoint state on the
// simulated clock.
func gatedSim(t *testing.T, cfg *vrouterv1.VRouterConfig) (*simManager, *meteredProxmox, *outage) {
	t.Helper()
	clock := newSimClock()
	pve := &meteredProxmox{scriptCountingProxmox: &scriptCountingProxmox{}, clock: clock}
	api := &outage{next: pve}
	m := newSimManager(t, cfg, api, clock)
	t.Cleanup(api.release)
	registry := endpoint.NewRegistry(endpoint.Options{Now: clock.Now})
	m.r.Endpoints = registry
	m.r.ProxmoxRequestTimeout = simRequestTimeout
	m.target = &VRouterTargetReconciler{Client: m.api, Scheme: m.r.Scheme, Endpoints: registry,
		ProxmoxRequestTimeout: simRequestTimeout, Now: clock.Now}
	m.setSender = func(sender string) { api.sender.Store(sender) }
	start := clock.Now()
	m.targetAt = &start
	return m, pve, api
}

func reasonOf(cfg *vrouterv1.VRouterConfig, condType string) string {
	if c := meta.FindStatusCondition(cfg.Status.Conditions, condType); c != nil {
		return c.Reason
	}
	return ""
}

// An apply is in flight when the API goes down, and stays down for longer
// than the apply timeout. No answer is no news of the exec: the config keeps
// its pid and phase, is not failed, and is not written. When the API answers
// again, the result of the exec is read and the config is Applied.
func TestEndpointDown_InFlightApplyIsNotJudged(t *testing.T) {
	m, pve, api := gatedSim(t, pendingConfig())
	pve.scriptRunning = true
	m.runUntil(m.clock.Now().Add(time.Minute), func() bool { return readC1(t, m.api).Status.ExecPID > 0 })
	inFlight := readC1(t, m.api)
	if inFlight.Status.Phase != vrouterv1.PhaseApplying {
		t.Fatalf("phase %q, want Applying", inFlight.Status.Phase)
	}

	api.down.Store(true)
	writes, runs := m.writes, m.runs
	m.runUntil(inFlight.Status.ExecStartedTime.Add(execApplyTimeout+3*time.Minute), nil)

	got := readC1(t, m.api)
	if got.Status.ExecPID != inFlight.Status.ExecPID || got.Status.Phase != vrouterv1.PhaseApplying ||
		!got.Status.ExecStartedTime.Equal(inFlight.Status.ExecStartedTime) {
		t.Fatalf("after the outage: pid %d phase %q started %v; want pid %d, Applying, %v",
			got.Status.ExecPID, got.Status.Phase, got.Status.ExecStartedTime,
			inFlight.Status.ExecPID, inFlight.Status.ExecStartedTime)
	}
	if n := m.writes - writes; n != 0 {
		t.Fatalf("%d writes during the outage, want 0", n)
	}
	if m.errs != 0 {
		t.Fatalf("%d reconcile errors, want 0", m.errs)
	}
	// One request opens the outage; after that, one probe of the target
	// poll per hold: 15 s, 30 s, 1 min, then 2 min each. The config
	// controller sends at most the first one.
	if n := api.requests(); n > 8 {
		t.Fatalf("%d requests reached the dead API in %d reconciles, want one per hold", n, m.runs-runs)
	}
	if n := api.requestsBy("config"); n > 1 {
		t.Fatalf("the config controller sent %d requests to the dead API, want at most the first", n)
	}
	t.Logf("outage: %d reconciles, %d requests to the dead API", m.runs-runs, api.requests())

	api.down.Store(false)
	pve.mu.Lock()
	pve.scriptRunning = false
	pve.mu.Unlock()
	up := m.clock.Now()
	m.runUntil(up.Add(endpoint.HoldMax+time.Minute), func() bool {
		return readC1(t, m.api).Status.Phase == vrouterv1.PhaseApplied
	})
	got = readC1(t, m.api)
	if got.Status.Phase != vrouterv1.PhaseApplied || pve.runs() != 1 {
		t.Fatalf("after recovery: phase %q, %d loads; want Applied, 1", got.Status.Phase, pve.runs())
	}
	if waited := m.clock.Now().Sub(up); waited > endpoint.HoldMax+endpointRecheckInterval+execPollInterval+time.Second {
		t.Fatalf("result read %s after the API answered, want within the longest hold and one recheck", waited)
	}
}

// A config that would dispatch while its API is down waits as Pending with
// an EndpointUnreachable report, written once for the outage, and no
// reconcile returns an error, so the manager never backs off. When the API
// answers, the config is applied within the longest hold.
func TestEndpointDown_PendingConfigWaitsAndRecovers(t *testing.T) {
	m, pve, api := gatedSim(t, pendingConfig())
	api.down.Store(true)
	start := m.clock.Now()
	m.runUntil(start.Add(20*time.Minute), nil)

	got := readC1(t, m.api)
	if got.Status.Phase != vrouterv1.PhasePending || got.Status.ExecPID != 0 {
		t.Fatalf("phase %q pid %d, want Pending and no dispatch", got.Status.Phase, got.Status.ExecPID)
	}
	if reasonOf(got, vrouterv1.ConditionApplyDeferred) != reasonEndpointUnreachable ||
		reasonOf(got, vrouterv1.ConditionApplied) != reasonEndpointUnreachable {
		t.Fatalf("conditions %+v, want ApplyDeferred and Applied=False with reason %s", got.Status.Conditions, reasonEndpointUnreachable)
	}
	if applied := meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionApplied); applied.Status != metav1.ConditionFalse {
		t.Fatalf("Applied = %s, want False", applied.Status)
	}
	if m.writes != 1 {
		t.Fatalf("%d writes in a 20 min outage, want 1", m.writes)
	}
	if m.errs != 0 {
		t.Fatalf("%d reconcile errors, want 0: an error backs the config off", m.errs)
	}
	if m.maxRequeue > endpointRecheckInterval {
		t.Fatalf("longest requeue %s, want at most %s", m.maxRequeue, endpointRecheckInterval)
	}
	if n := api.requestsBy("config"); n > 1 {
		t.Fatalf("the config controller sent %d requests to the dead API, want at most the first", n)
	}
	t.Logf("20 min outage: %d reconciles, %d requests to the dead API, longest requeue %s",
		m.runs, api.requests(), m.maxRequeue)

	api.down.Store(false)
	up := m.clock.Now()
	m.runUntil(up.Add(endpoint.HoldMax+time.Minute), func() bool {
		return readC1(t, m.api).Status.Phase == vrouterv1.PhaseApplied
	})
	got = readC1(t, m.api)
	if got.Status.Phase != vrouterv1.PhaseApplied || pve.runs() != 1 {
		t.Fatalf("after recovery: phase %q, %d loads; want Applied, 1", got.Status.Phase, pve.runs())
	}
	if waited := m.clock.Now().Sub(up); waited > endpoint.HoldMax+endpointRecheckInterval+execPollInterval+time.Second {
		t.Fatalf("applied %s after the API answered, want within the longest hold and one recheck", waited)
	}
	if meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionApplyDeferred) != nil {
		t.Fatalf("conditions %+v keep ApplyDeferred after the apply", got.Status.Conditions)
	}
}

// A config that does not need a dispatch, here one already Applied, is not
// written while its API is down.
func TestEndpointDown_AppliedConfigIsNotWritten(t *testing.T) {
	m, _, api := gatedSim(t, pendingConfig())
	m.runUntil(m.clock.Now().Add(time.Minute), func() bool {
		return readC1(t, m.api).Status.Phase == vrouterv1.PhaseApplied
	})
	api.down.Store(true)
	writes := m.writes
	m.event()
	m.runUntil(m.clock.Now().Add(10*time.Minute), nil)
	m.event()
	m.runUntil(m.clock.Now().Add(time.Minute), nil)
	if n := m.writes - writes; n != 0 || m.errs != 0 {
		t.Fatalf("%d writes and %d errors during the outage, want none", n, m.errs)
	}
	if got := readC1(t, m.api); got.Status.Phase != vrouterv1.PhaseApplied {
		t.Fatalf("phase %q, want Applied kept", got.Status.Phase)
	}
}

// A readiness check that a guest agent never ends runs out of
// checkReadyTimeout. That is a router that is not ready, as before: the
// config is Pending and retried, not Failed. The cut request had an open
// connection and was ended by the caller, so the API is not held either.
func TestCheckReadyTimeout_IsRouterNotReady(t *testing.T) {
	clock := newSimClock()
	pve := &meteredProxmox{scriptCountingProxmox: &scriptCountingProxmox{}, clock: clock}
	release := make(chan struct{})
	defer close(release)
	hang := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/agent/ping") {
			waitUntilGone(r, release)
			return
		}
		pve.ServeHTTP(w, r)
	})
	m := newSimManager(t, pendingConfig(), hang, clock)
	registry := endpoint.NewRegistry(endpoint.Options{Now: clock.Now})
	m.r.Endpoints = registry
	m.r.readyTimeout = 200 * time.Millisecond

	res, err := m.r.Reconcile(t.Context(), m.req)
	if err != nil {
		t.Fatalf("Reconcile() error = %v, want the router-not-ready requeue", err)
	}
	got := readC1(t, m.api)
	if got.Status.Phase != vrouterv1.PhasePending || res.RequeueAfter != 10*time.Second {
		t.Fatalf("phase %q requeue %s, want Pending and the 10 s retry of a router that is not ready",
			got.Status.Phase, res.RequeueAfter)
	}
	if reasonOf(got, vrouterv1.ConditionApplied) == reasonEndpointUnreachable {
		t.Fatal("a cut readiness check was reported as an unreachable endpoint")
	}
	if _, err := registry.Begin(context.Background(), proxmoxEndpointOf(t, m)); err != nil {
		t.Fatalf("the API is held after a readiness check the caller cut: %v", err)
	}
}

// A Proxmox API that stops answering is held. Each sync in the outage then
// fails at once, sends no request until a probe is due, and leaves the
// EndpointUnreachable condition as it is, so a sync writes only its attempt
// time.
func TestProxmoxClusterSync_HeldEndpointWritesOncePerSync(t *testing.T) {
	pve := &syncAPI{}
	api := &outage{next: pve}
	api.down.Store(true)
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	t.Cleanup(api.release)
	cl, scheme := syncFixture(t, srv.URL)
	clock := newTestClock()
	q := &ownWriteQueue{api: cl, cluster: pveKey}
	r := &ProxmoxClusterReconciler{Client: q.client(), Scheme: scheme, Now: clock.Now,
		Endpoints:             endpoint.NewRegistry(endpoint.Options{Now: clock.Now}),
		ProxmoxRequestTimeout: simRequestTimeout}
	run := func() error {
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: pveKey})
		return err
	}

	q.drain(t, run)
	first := meta.FindStatusCondition(readCluster(t, cl).Status.Conditions, "Synced")
	if first == nil || first.Reason != reasonEndpointUnreachable {
		t.Fatalf("Synced condition = %+v, want reason %s", first, reasonEndpointUnreachable)
	}
	for i := range 5 {
		clock.advance(syncTestInterval)
		before := len(q.events)
		if runs := q.drain(t, run); runs > 2 {
			t.Fatalf("sync %d: %d reconciles, want the sync and the one its attempt write queues", i+2, runs)
		}
		if n := len(q.events) - before; n != 1 {
			t.Fatalf("sync %d: %d writes, want 1 (the attempt time)", i+2, n)
		}
		cond := meta.FindStatusCondition(readCluster(t, cl).Status.Conditions, "Synced")
		if cond.Message != first.Message || cond.Reason != first.Reason {
			t.Fatalf("sync %d changed the condition to %+v", i+2, cond)
		}
	}
	// Five syncs over 5 min: the first request opened the outage, then a
	// probe after 15 s, 30 s, 1 min and 2 min of hold.
	if n := api.requests(); n > 5 {
		t.Fatalf("%d requests reached the dead API in 6 syncs, want one per hold", n)
	}

	api.down.Store(false)
	clock.advance(endpoint.HoldMax)
	q.drain(t, run)
	if cond := meta.FindStatusCondition(readCluster(t, cl).Status.Conditions, "Synced"); cond.Status != metav1.ConditionTrue {
		t.Fatalf("after recovery Synced = %+v, want True", cond)
	}
}

// proxmoxEndpointOf returns the endpoint key of the Proxmox API of c1's
// target.
func proxmoxEndpointOf(t *testing.T, m *simManager) string {
	t.Helper()
	var cluster vrouterv1.ProxmoxCluster
	if err := m.api.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "pve"}, &cluster); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(cluster.Spec.Endpoints[0])
	if err != nil {
		t.Fatal(err)
	}
	return endpoint.Key(u)
}

// The poll of an exec in flight gets no answer while every other call of the
// reconcile, the readiness check too, does: the gate holds the endpoint, and
// each probe that passes the running and readiness checks fails again at the
// poll. Past the apply timeout this is
// still no news of the exec: it keeps its pid and is not failed. When the
// poll answers, the result is read.
func TestEndpointDown_UnansweredPollIsNotJudged(t *testing.T) {
	m, pve, api := gatedSim(t, pendingConfig())
	pve.scriptRunning = true
	m.runUntil(m.clock.Now().Add(time.Minute), func() bool { return readC1(t, m.api).Status.ExecPID > 0 })
	inFlight := readC1(t, m.api)

	pid := strconv.FormatInt(inFlight.Status.ExecPID, 10)
	api.only = func(r *http.Request) bool {
		return strings.HasSuffix(r.URL.Path, "/agent/exec-status") && r.URL.Query().Get("pid") == pid
	}
	api.down.Store(true)
	m.event()
	m.runUntil(inFlight.Status.ExecStartedTime.Add(execApplyTimeout+3*time.Minute), nil)

	got := readC1(t, m.api)
	if got.Status.ExecPID != inFlight.Status.ExecPID || got.Status.Phase != vrouterv1.PhaseApplying {
		t.Fatalf("after the outage: pid %d phase %q, want pid %d and Applying",
			got.Status.ExecPID, got.Status.Phase, inFlight.Status.ExecPID)
	}
	if api.requests() < 2 {
		t.Fatalf("%d polls reached the dead path, want the probes to reach it past the apply timeout", api.requests())
	}
	if m.errs != 0 {
		t.Fatalf("%d reconcile errors, want 0", m.errs)
	}

	api.down.Store(false)
	pve.mu.Lock()
	pve.scriptRunning = false
	pve.mu.Unlock()
	m.runUntil(m.clock.Now().Add(endpoint.HoldMax+time.Minute), func() bool {
		return readC1(t, m.api).Status.Phase == vrouterv1.PhaseApplied
	})
	if got := readC1(t, m.api); got.Status.Phase != vrouterv1.PhaseApplied {
		t.Fatalf("after recovery: phase %q, want Applied", got.Status.Phase)
	}
}

// When the endpoint answers again but the router is not ready, the config
// does not dispatch, so no dispatch replaces the outage report. The report
// must still go: the endpoint answers, and the config no longer waits for it.
func TestEndpointDown_ReportRemovedWhenEndpointAnswers(t *testing.T) {
	m, _, api := gatedSim(t, pendingConfig())
	api.next = notReadyProxmox{}
	api.down.Store(true)
	m.runUntil(m.clock.Now().Add(time.Minute), nil)
	if got := readC1(t, m.api); reasonOf(got, vrouterv1.ConditionApplyDeferred) != reasonEndpointUnreachable {
		t.Fatalf("conditions %+v, want the outage report", got.Status.Conditions)
	}

	api.down.Store(false)
	m.runUntil(m.clock.Now().Add(endpoint.HoldMax+time.Minute), nil)
	got := readC1(t, m.api)
	if reasonOf(got, vrouterv1.ConditionApplyDeferred) == reasonEndpointUnreachable ||
		reasonOf(got, vrouterv1.ConditionApplied) == reasonEndpointUnreachable {
		t.Fatalf("conditions %+v keep the outage report after the endpoint answered", got.Status.Conditions)
	}
	if got.Status.Phase != vrouterv1.PhasePending {
		t.Fatalf("phase %q, want Pending: the router is not ready", got.Status.Phase)
	}
}

// waitUntilGone waits until the client ends r or stop is closed. It reads
// the body first and puts a copy back for a later handler: the server
// cancels the context of a request only once its body was read, so a
// handler that waits on an unread POST body would never end, and the
// server's Close would wait for it for ever.
func waitUntilGone(r *http.Request, stop <-chan struct{}) {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	select {
	case <-r.Context().Done():
	case <-stop:
	}
}
