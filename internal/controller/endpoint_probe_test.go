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
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider/endpoint"
)

// always500 is a Proxmox API that answers every request with HTTP 500.
type always500 struct{}

func (always500) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "pvedaemon not running", http.StatusInternalServerError)
}

// An endpoint that answers again, with an error on every call, is no longer
// unreachable: the outage report of the config goes, and the error is the
// config's state, as for any error answer.
func TestEndpointAnswersWithError_ReportRemoved(t *testing.T) {
	m, _, api := gatedSim(t, pendingConfig())
	api.down.Store(true)
	m.runUntil(m.clock.Now().Add(time.Minute), nil)
	if got := readC1(t, m.api); reasonOf(got, vrouterv1.ConditionApplyDeferred) != reasonEndpointUnreachable {
		t.Fatalf("conditions %+v, want the outage report", got.Status.Conditions)
	}
	api.next = always500{}
	api.down.Store(false)
	reportGone := func() bool {
		got := readC1(t, m.api)
		return reasonOf(got, vrouterv1.ConditionApplyDeferred) != reasonEndpointUnreachable &&
			reasonOf(got, vrouterv1.ConditionApplied) != reasonEndpointUnreachable
	}
	up := m.clock.Now()
	m.runUntil(up.Add(endpoint.HoldMax+2*vmRunningPollInterval), reportGone)
	if !reportGone() {
		got := readC1(t, m.api)
		t.Fatalf("after the endpoint answers HTTP 500: conditions %+v message %q; want the outage report removed",
			got.Status.Conditions, got.Status.Message)
	}
	t.Logf("report removed %s after the endpoint answered with HTTP 500", m.clock.Now().Sub(up))
}

// A ProxmoxCluster sync whose endpoint answers again with an error replaces
// the EndpointUnreachable reason with the reason of the error.
func TestProxmoxClusterSync_ErrorAnswerReplacesReport(t *testing.T) {
	pve := &syncAPI{down: true}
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
	if cond := meta.FindStatusCondition(readCluster(t, cl).Status.Conditions, "Synced"); cond == nil ||
		cond.Reason != reasonEndpointUnreachable {
		t.Fatalf("Synced = %+v, want reason %s", cond, reasonEndpointUnreachable)
	}
	api.down.Store(false)
	clock.advance(syncTestInterval)
	q.drain(t, run)
	if cond := meta.FindStatusCondition(readCluster(t, cl).Status.Conditions, "Synced"); cond.Reason != "FetchFailed" {
		t.Fatalf("after an error answer Synced = %+v, want reason FetchFailed", cond)
	}
}

// failEndpoint records one call to the endpoint of rawURL that got no
// answer, as another controller's call would.
func failEndpoint(t *testing.T, r *endpoint.Registry, rawURL string) {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	a, err := r.Begin(context.Background(), endpoint.Key(u))
	if err != nil {
		t.Fatal(err)
	}
	_ = a.End(context.Background(), endpoint.Failed, &endpoint.TimeoutError{After: 30 * time.Second})
}

// A sync that the gate skips sends no request and learns nothing: the
// targets keep their running state. A sync whose request fails marks them
// stopped, as before.
func TestProxmoxClusterSync_SkipKeepsTargetState(t *testing.T) {
	pve := &syncAPI{}
	api := &outage{next: pve}
	api.down.Store(true)
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	t.Cleanup(api.release)
	cl, scheme := syncFixture(t, srv.URL)
	clock := newTestClock()
	registry := endpoint.NewRegistry(endpoint.Options{Now: clock.Now})
	failEndpoint(t, registry, srv.URL)
	q := &ownWriteQueue{api: cl, cluster: pveKey}
	r := &ProxmoxClusterReconciler{Client: q.client(), Scheme: scheme, Now: clock.Now,
		Endpoints: registry, ProxmoxRequestTimeout: simRequestTimeout}
	run := func() error {
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: pveKey})
		return err
	}

	q.drain(t, run)
	if n := api.requests(); n != 0 {
		t.Fatalf("a sync of a held endpoint sent %d requests", n)
	}
	for _, name := range []string{"r1", "r2"} {
		if !readTarget(t, cl, name).Status.VMRunning {
			t.Fatalf("target %s marked stopped by a sync that sent no request", name)
		}
	}
	if cond := meta.FindStatusCondition(readCluster(t, cl).Status.Conditions, "Synced"); cond == nil ||
		cond.Reason != reasonEndpointUnreachable {
		t.Fatalf("Synced = %+v, want reason %s", cond, reasonEndpointUnreachable)
	}

	clock.advance(syncTestInterval)
	q.drain(t, run)
	if n := api.requests(); n != 1 {
		t.Fatalf("the probe sync sent %d requests, want 1", n)
	}
	for _, name := range []string{"r1", "r2"} {
		if readTarget(t, cl, name).Status.VMRunning {
			t.Fatalf("target %s kept running after a sync whose request failed", name)
		}
	}
}

// A target poll that the gate skips sends no request and keeps vmRunning.
func TestTargetPoll_SkipKeepsVMRunning(t *testing.T) {
	api := &outage{next: always500{}}
	api.down.Store(true)
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	t.Cleanup(api.release)
	cl, scheme := syncFixture(t, srv.URL)
	clock := newTestClock()
	registry := endpoint.NewRegistry(endpoint.Options{Now: clock.Now})
	failEndpoint(t, registry, srv.URL)
	r := &VRouterTargetReconciler{Client: cl, Scheme: scheme, Endpoints: registry,
		ProxmoxRequestTimeout: simRequestTimeout, Now: clock.Now}
	res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "r1"}})
	if err != nil || res.RequeueAfter != endpoint.HoldInitial {
		t.Fatalf("Reconcile() = %+v, %v; want a requeue at the end of the hold", res, err)
	}
	if n := api.requests(); n != 0 {
		t.Fatalf("a skipped poll sent %d requests", n)
	}
	if !readTarget(t, cl, "r1").Status.VMRunning {
		t.Fatal("a skipped poll changed vmRunning")
	}
}

// probeSite is one Proxmox API of probeSim with its target and config.
type probeSite struct {
	api    *outage
	pve    *meteredProxmox
	key    string
	target ctrl.Request
	config ctrl.Request
}

// simItem is one object on the simulated work queue of its controller.
type simItem struct {
	sender string
	req    ctrl.Request
	run    func(context.Context, ctrl.Request) (ctrl.Result, error)
	queued bool
	next   *time.Time
}

// probeSim is a simulated manager with one VRouterConfig and one
// VRouterTarget per Proxmox API, all on one simulated clock and one endpoint
// state, as in the operator.
type probeSim struct {
	t       *testing.T
	clock   *simClock
	api     client.Client
	reg     *endpoint.Registry
	sites   []*probeSite
	items   []*simItem
	rv      map[string]string
	runs    int
	slowest map[string]time.Duration
	// afterRun runs after each reconcile with the item that ran.
	afterRun func(*simItem)
}

func newProbeSim(t *testing.T, sites int) *probeSim {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := vrouterv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	clock := newSimClock()
	s := &probeSim{t: t, clock: clock, reg: endpoint.NewRegistry(endpoint.Options{Now: clock.Now}),
		rv: map[string]string{}, slowest: map[string]time.Duration{}}
	objs := make([]client.Object, 0, 4*sites)
	for i := range sites {
		pve := &meteredProxmox{scriptCountingProxmox: &scriptCountingProxmox{}, clock: clock}
		api := &outage{next: pve}
		srv := httptest.NewServer(api)
		t.Cleanup(srv.Close)
		t.Cleanup(api.release)
		u, _ := url.Parse(srv.URL)
		name := fmt.Sprintf("r%d", i)
		cluster := fmt.Sprintf("pve%d", i)
		for _, o := range proxmoxTargetObjects(srv.URL) {
			switch o := o.(type) {
			case *vrouterv1.VRouterTarget:
				o.Name = name
				o.Spec.Provider.Proxmox.ClusterRef.Name = cluster
			case *vrouterv1.ProxmoxCluster:
				o.Name = cluster
			default:
				if i > 0 {
					continue
				}
			}
			objs = append(objs, o)
		}
		cfg := pendingConfig()
		cfg.Name = fmt.Sprintf("c%d", i)
		cfg.Spec.TargetRef.Name = name
		objs = append(objs, cfg)
		s.sites = append(s.sites, &probeSite{api: api, pve: pve, key: endpoint.Key(u),
			target: ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: name}},
			config: ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: cfg.Name}}})
	}
	s.api = fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&vrouterv1.VRouterConfig{}, &vrouterv1.VRouterTarget{}).
		WithObjects(objs...).Build()
	cr := &VRouterConfigReconciler{Client: s.api, Scheme: scheme, Now: clock.Now, Endpoints: s.reg,
		ProxmoxRequestTimeout: simRequestTimeout}
	tr := &VRouterTargetReconciler{Client: s.api, Scheme: scheme, Now: clock.Now, Endpoints: s.reg,
		ProxmoxRequestTimeout: simRequestTimeout}
	for _, site := range s.sites {
		s.items = append(s.items,
			&simItem{sender: "config", req: site.config, run: cr.Reconcile, queued: true},
			&simItem{sender: "target", req: site.target, run: tr.Reconcile, queued: true})
	}
	return s
}

// resourceVersion returns the resourceVersion of the object of item.
func (s *probeSim) resourceVersion(item *simItem) string {
	var obj client.Object = &vrouterv1.VRouterConfig{}
	if item.sender == "target" {
		obj = &vrouterv1.VRouterTarget{}
	}
	if err := s.api.Get(s.t.Context(), item.req.NamespacedName, obj); err != nil {
		s.t.Fatal(err)
	}
	return obj.GetResourceVersion()
}

// runOne runs the reconcile of the item at index idx and queues what it
// asks for. A write to a config queues it again; a write to a target queues
// its config, which comes just before it in items.
func (s *probeSim) runOne(idx int) {
	item := s.items[idx]
	s.t.Helper()
	s.runs++
	if s.runs > 100000 {
		s.t.Fatal("more than 100000 reconciles: the simulation does not settle")
	}
	item.queued = false
	for _, site := range s.sites {
		site.api.sender.Store(item.sender)
	}
	start := time.Now()
	res, err := item.run(s.t.Context(), item.req)
	took := time.Since(start)
	s.slowest[item.sender] = max(s.slowest[item.sender], took)
	s.clock.step(time.Millisecond)
	next := res.RequeueAfter
	if err != nil {
		next = 5 * time.Millisecond
	}
	if next > 0 {
		at := s.clock.Now().Add(next)
		if item.next == nil || at.Before(*item.next) {
			item.next = &at
		}
	}
	key := item.sender + "/" + item.req.Name
	if rv := s.resourceVersion(item); rv != s.rv[key] {
		if s.rv[key] != "" {
			if item.sender == "target" {
				s.items[idx-1].queued = true
			} else {
				item.queued = true
			}
		}
		s.rv[key] = rv
	}
	if s.afterRun != nil {
		s.afterRun(item)
	}
}

// runUntil runs reconciles in queue order until the simulated clock reaches
// end, or until done reports true after a reconcile.
func (s *probeSim) runUntil(end time.Time, done func() bool) {
	s.t.Helper()
	for {
		ready := -1
		var next *time.Time
		for i, item := range s.items {
			if item.next != nil && !item.next.After(s.clock.Now()) {
				item.next = nil
				item.queued = true
			}
			if item.queued && ready < 0 {
				ready = i
			}
			if item.next != nil && (next == nil || item.next.Before(*next)) {
				next = item.next
			}
		}
		if ready < 0 {
			if next == nil || next.After(end) {
				s.clock.advanceTo(end)
				return
			}
			s.clock.advanceTo(*next)
			continue
		}
		if s.clock.Now().After(end) {
			return
		}
		s.runOne(ready)
		if done != nil && done() {
			return
		}
	}
}

func (s *probeSim) config(i int) *vrouterv1.VRouterConfig {
	s.t.Helper()
	var cfg vrouterv1.VRouterConfig
	if err := s.api.Get(s.t.Context(), s.sites[i].config.NamespacedName, &cfg); err != nil {
		s.t.Fatal(err)
	}
	return &cfg
}

// held reports whether the API of site i is held.
func (s *probeSim) held(i int) bool { return s.reg.Check(s.sites[i].key) != nil }

// bumpSpec changes the spec of the config of site i to generation gen.
func (s *probeSim) bumpSpec(i int, gen int64) {
	s.t.Helper()
	cfg := s.config(i)
	cfg.Spec.Config = fmt.Sprintf("generation-%d", gen)
	cfg.Generation = gen
	if err := s.api.Update(s.t.Context(), cfg); err != nil {
		s.t.Fatal(err)
	}
	s.items[2*i].queued = true
}

// With several dead endpoints, the VRouterConfig controller sends no request
// to them after the first call found each dead: the polls of the targets
// carry every probe. No reconcile of the config controller waits for a dead
// endpoint after that, so a config behind a healthy endpoint is applied
// without delay. When a probe gets an answer, the config behind that
// endpoint is dispatched within endpointRecheckInterval.
func TestProbes_ConfigWorkerSendsNoProbe(t *testing.T) {
	const dead = 5
	s := newProbeSim(t, dead+1)
	healthy := dead
	for i := range dead {
		s.sites[i].api.down.Store(true)
	}
	allHeld := func() bool {
		for i := range dead {
			if !s.held(i) {
				return false
			}
		}
		return true
	}
	start := s.clock.Now()
	s.runUntil(start.Add(time.Minute), func() bool {
		return allHeld() && s.config(healthy).Status.Phase == vrouterv1.PhaseApplied
	})
	if !allHeld() || s.config(healthy).Status.Phase != vrouterv1.PhaseApplied {
		t.Fatalf("after %s: all dead APIs held %v, healthy config phase %q", s.clock.Now().Sub(start), allHeld(),
			s.config(healthy).Status.Phase)
	}
	firstCalls := map[string]int{}
	firstConfigCalls := make([]int, dead)
	for i := range dead {
		firstConfigCalls[i] = s.sites[i].api.requestsBy("config")
		firstCalls["config"] += firstConfigCalls[i]
		firstCalls["target"] += s.sites[i].api.requestsBy("target")
	}
	t.Logf("first detection: %d requests from the config controller, %d from the target controller",
		firstCalls["config"], firstCalls["target"])

	s.slowest = map[string]time.Duration{}
	for gen := int64(2); gen <= 6; gen++ {
		s.bumpSpec(healthy, gen)
		bumped := s.clock.Now()
		s.runUntil(bumped.Add(4*time.Minute), func() bool {
			c := s.config(healthy)
			return c.Status.Phase == vrouterv1.PhaseApplied && c.Status.ObservedGeneration == gen
		})
		if c := s.config(healthy); c.Status.Phase != vrouterv1.PhaseApplied || c.Status.ObservedGeneration != gen {
			t.Fatalf("generation %d of the healthy config: phase %q observed %d", gen, c.Status.Phase, c.Status.ObservedGeneration)
		}
		if took := s.clock.Now().Sub(bumped); took > execPollInterval+time.Second {
			t.Fatalf("generation %d applied %s after the change, want within one exec poll", gen, took)
		}
		s.runUntil(s.clock.Now().Add(4*time.Minute), nil)
	}
	probes := 0
	for i := range dead {
		if n := s.sites[i].api.requestsBy("config") - firstConfigCalls[i]; n != 0 {
			t.Fatalf("API %d: the config controller sent %d requests after the first detection, want 0", i, n)
		}
		probes += s.sites[i].api.requestsBy("target")
	}
	if probes <= firstCalls["target"] {
		t.Fatalf("the target polls sent %d requests in the outage, want the probes", probes-firstCalls["target"])
	}
	if s.slowest["config"] >= simRequestTimeout*9/10 {
		t.Fatalf("a config reconcile took %v during the outage: it waited for a dead API", s.slowest["config"])
	}
	t.Logf("outage of %s: %d probes by the target controller, 0 requests by the config controller; "+
		"slowest config reconcile %v, slowest target reconcile %v",
		s.clock.Now().Sub(start), probes-firstCalls["target"], s.slowest["config"], s.slowest["target"])

	// The API of site 0 answers again; the next probe finds it, and the
	// config behind it is dispatched within endpointRecheckInterval.
	s.sites[0].api.down.Store(false)
	var answered time.Time
	s.afterRun = func(item *simItem) {
		if answered.IsZero() && item.req == s.sites[0].target && !s.held(0) {
			answered = s.clock.Now()
		}
	}
	s.runUntil(s.clock.Now().Add(endpoint.HoldMax+vmRunningPollInterval), func() bool {
		return s.config(0).Status.ExecPID > 0 || s.config(0).Status.Phase == vrouterv1.PhaseApplied
	})
	if answered.IsZero() {
		t.Fatal("no probe found the API that answers again")
	}
	if waited := s.clock.Now().Sub(answered); waited > endpointRecheckInterval+time.Second {
		t.Fatalf("config dispatched %s after the probe got an answer, want within %s", waited, endpointRecheckInterval)
	}
	s.runUntil(s.clock.Now().Add(time.Minute), func() bool { return s.config(0).Status.Phase == vrouterv1.PhaseApplied })
	if got := s.config(0); got.Status.Phase != vrouterv1.PhaseApplied ||
		meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionApplyDeferred) != nil {
		t.Fatalf("config 0 after recovery: phase %q conditions %+v", got.Status.Phase, got.Status.Conditions)
	}
}

// An API that answers every GET (the poll of the target, so its probes) and
// no POST (the guest agent calls of the config) stays one outage: each
// failure soon after an answer continues it with the doubled hold, so the
// config worker waits for the API about once per hold and not once per
// HoldInitial. The report of the config is written once: it names the start
// and the cause of the outage, which do not change, and the answered VM
// status of a reconcile that goes on to the readiness check does not remove
// it. When the API answers again, the config is applied.
func TestHalfDeadEndpoint_HoldGrowsAndReportIsWrittenOnce(t *testing.T) {
	s := newProbeSim(t, 2)
	s.sites[0].api.only = func(r *http.Request) bool { return r.Method != http.MethodGet }
	s.sites[0].api.down.Store(true)
	writes := 0
	last := ""
	s.afterRun = func(item *simItem) {
		if item.req != s.sites[0].config {
			return
		}
		if rv := s.resourceVersion(item); rv != last {
			writes++
			last = rv
		}
	}
	start := s.clock.Now()
	s.runUntil(start.Add(10*time.Minute), nil)
	waits := s.sites[0].api.requestsBy("config")
	c0 := s.config(0)
	t.Logf("10 min half-dead API: %d requests of the config worker without an answer (each %s), "+
		"%d status writes of its config; slowest config reconcile %v",
		waits, simRequestTimeout, writes, s.slowest["config"])
	// Holds of 15 s, 30 s, 1 min and then 2 min fit about 7 waits in 10 min;
	// a hold that starts at HoldInitial each time gives 11 or more.
	if waits > 8 {
		t.Fatalf("the config worker waited for the half-dead API %d times in 10 min, want at most 8", waits)
	}
	if writes != 1 {
		t.Fatalf("the config status was written %d times, want once", writes)
	}
	if c0.Status.Phase != vrouterv1.PhasePending || !strings.Contains(c0.Status.Message, start.UTC().Format(time.RFC3339)) {
		t.Fatalf("config 0: phase %q message %q, want Pending with the start of the outage", c0.Status.Phase, c0.Status.Message)
	}
	s.sites[0].api.down.Store(false)
	s.runUntil(s.clock.Now().Add(endpoint.HoldMax+vmRunningPollInterval+time.Minute), func() bool {
		return s.config(0).Status.Phase == vrouterv1.PhaseApplied
	})
	if got := s.config(0); got.Status.Phase != vrouterv1.PhaseApplied {
		t.Fatalf("config 0 after the API answers: phase %q message %q", got.Status.Phase, got.Status.Message)
	}
}
