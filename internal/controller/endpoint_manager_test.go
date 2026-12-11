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
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider/endpoint"
)

// managerRequestTimeout is the Proxmox request timeout of the manager-level
// outage test, short so the test runs in seconds.
const managerRequestTimeout = 2 * time.Second

// deadVMIDs are the VMs behind the Proxmox API that stops answering.
var deadVMIDs = []int{201, 202, 203, 204, 205, 206, 207, 208}

var qemuPath = regexp.MustCompile(`/qemu/(\d+)/`)

// multiVMProxmox is a Proxmox API for several running VMs on node pve1,
// each with its own guest.
type multiVMProxmox struct {
	vmids  []int
	mu     sync.Mutex
	guests map[int]*scriptCountingProxmox
}

func (f *multiVMProxmox) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api2/json/cluster/resources" {
		vms := make([]map[string]any, 0, len(f.vmids))
		for _, id := range f.vmids {
			vms = append(vms, map[string]any{"vmid": id, "node": "pve1"})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": vms})
		return
	}
	id := 0
	if m := qemuPath.FindStringSubmatch(r.URL.Path); m != nil {
		id, _ = strconv.Atoi(m[1])
	}
	f.mu.Lock()
	if f.guests == nil {
		f.guests = map[int]*scriptCountingProxmox{}
	}
	g, ok := f.guests[id]
	if !ok {
		g = &scriptCountingProxmox{}
		f.guests[id] = g
	}
	f.mu.Unlock()
	g.ServeHTTP(w, r)
}

// silentUntilRevived holds every request without an answer until revive,
// then serves them from next.
type silentUntilRevived struct {
	next    http.Handler
	revived chan struct{}
	once    sync.Once
}

func (s *silentUntilRevived) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	waitUntilGone(r, s.revived)
	select {
	case <-s.revived:
		s.next.ServeHTTP(w, r)
	default:
	}
}

func (s *silentUntilRevived) revive() { s.once.Do(func() { close(s.revived) }) }

// outageResult is what one manager run measured. A time that was not
// reached within outageLimit is notReached.
type outageResult struct {
	// dispatched and applied are the times from the start of the manager
	// to the dispatch and to the apply of the working config.
	dispatched, applied time.Duration
	// reapplied is the time from a spec change of the working config, made
	// when the outage has run for outageSettle, to its apply.
	reapplied time.Duration
	// recovered is the time from the revival of the silent API to the apply
	// of every config.
	recovered time.Duration
}

// outageSettle is how long the outage runs before the spec change of the
// working config, so the configs on the silent API are retried meanwhile.
const outageSettle = 10 * time.Second

// outageLimit bounds each wait of the outage test; notReached marks a wait
// that ran out.
const (
	outageLimit = time.Minute
	notReached  = time.Duration(-1)
)

// waitUntil polls cond until it is true or outageLimit passes, and returns
// the time since from, or notReached.
func waitUntil(from time.Time, cond func() bool) time.Duration {
	for end := time.Now().Add(outageLimit); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if cond() {
			return time.Since(from)
		}
	}
	return notReached
}

// runOutage starts a manager, with the VRouterConfig and VRouterTarget
// controllers, with one config on a working Proxmox API and one config on
// each VM behind an API that accepts connections and never answers. It
// measures the time to the dispatch and to the apply of the working config,
// checks that no config on the silent API fails, then revives that API and
// measures the time until every config is applied. The configs on the
// revived API wait for a probe of a target poll and then for their next
// recheck.
func runOutage(endpoints *endpoint.Registry) outageResult {
	healthy := httptest.NewServer(&multiVMProxmox{vmids: []int{100}})
	defer healthy.Close()
	silent := &silentUntilRevived{next: &multiVMProxmox{vmids: deadVMIDs}, revived: make(chan struct{})}
	dead := httptest.NewServer(silent)
	defer dead.Close()
	defer silent.revive()

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "outage-"}}
	Expect(k8sClient.Create(ctx, ns)).To(Succeed())

	s := runtime.NewScheme()
	Expect(corev1.AddToScheme(s)).To(Succeed())
	Expect(vrouterv1.AddToScheme(s)).To(Succeed())
	// The manager sees only this namespace: the configs of an earlier run
	// stay in the API server, and their APIs are closed.
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:     s,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: new(true)},
		Cache:      cache.Options{DefaultNamespaces: map[string]cache.Config{ns.Name: {}}},
	})
	Expect(err).NotTo(HaveOccurred())
	Expect((&VRouterConfigReconciler{
		Client: mgr.GetClient(), Scheme: s, RestConfig: cfg, SkipVMIWatch: true,
		Endpoints: endpoints, ProxmoxRequestTimeout: managerRequestTimeout,
	}).SetupWithManager(mgr)).To(Succeed())
	Expect((&VRouterTargetReconciler{
		Client: mgr.GetClient(), Scheme: s, RestConfig: cfg, SkipVMIWatch: true,
		Endpoints: endpoints, ProxmoxRequestTimeout: managerRequestTimeout,
	}).SetupWithManager(mgr)).To(Succeed())

	create := func(o client.Object) { Expect(k8sClient.Create(ctx, o)).To(Succeed()) }
	create(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "pve-creds", Namespace: ns.Name},
		Data:       map[string][]byte{"api-token-id": []byte("root@pam!test"), "api-token-secret": []byte("secret")},
	})
	for cluster, url := range map[string]string{"ok": healthy.URL, "dead": dead.URL} {
		create(&vrouterv1.ProxmoxCluster{
			ObjectMeta: metav1.ObjectMeta{Name: cluster, Namespace: ns.Name},
			Spec: vrouterv1.ProxmoxClusterSpec{
				Endpoints: []string{url}, CredentialsRef: vrouterv1.SecretReference{Name: "pve-creds"},
			},
		})
	}
	var names []string
	addConfig := func(name, cluster string, vmid int) {
		create(&vrouterv1.VRouterTarget{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name},
			Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
				Type:    vrouterv1.ProviderProxmox,
				Proxmox: &vrouterv1.ProxmoxConfig{VMID: vmid, ClusterRef: vrouterv1.NameRef{Name: cluster}},
			}},
		})
		create(&vrouterv1.VRouterConfig{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name},
			Spec: vrouterv1.VRouterConfigSpec{
				TargetRef: vrouterv1.NameRef{Name: name},
				Config:    "system {\n    host-name " + name + "\n}",
			},
		})
		names = append(names, name)
	}
	// The dead configs come first, so they are first in the queue.
	for _, id := range deadVMIDs {
		addConfig(fmt.Sprintf("dead-%d", id), "dead", id)
	}
	addConfig("healthy", "ok", 100)

	get := func(name string) *vrouterv1.VRouterConfig {
		var c vrouterv1.VRouterConfig
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: name}, &c)).To(Succeed())
		return &c
	}

	mgrCtx, mgrCancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- mgr.Start(mgrCtx) }()
	defer func() {
		mgrCancel()
		Eventually(done, 30*time.Second).Should(Receive(BeNil()))
	}()

	res := outageResult{dispatched: notReached, applied: notReached, reapplied: notReached}
	res.dispatched = waitUntil(start, func() bool {
		c := get("healthy")
		return c.Status.ExecPID > 0 || c.Status.Phase == vrouterv1.PhaseApplied
	})
	if res.dispatched != notReached {
		res.applied = waitUntil(start, func() bool { return get("healthy").Status.Phase == vrouterv1.PhaseApplied })
	}
	if res.applied != notReached {
		time.Sleep(outageSettle)
		healthyCfg := get("healthy")
		healthyCfg.Spec.Config = "system {\n    host-name healthy-2\n}"
		Expect(k8sClient.Update(ctx, healthyCfg)).To(Succeed())
		res.reapplied = waitUntil(time.Now(), func() bool {
			c := get("healthy")
			return c.Status.Phase == vrouterv1.PhaseApplied && c.Status.ObservedGeneration == c.Generation
		})
	}

	deadNames := names[:len(deadVMIDs)]
	for _, name := range deadNames {
		Eventually(func() string { return endpointReport(get(name)) }, 30*time.Second, 20*time.Millisecond).
			Should(Equal(reasonEndpointUnreachable), "config %s does not report the outage", name)
	}
	for _, name := range deadNames {
		c := get(name)
		Expect(c.Status.Phase).NotTo(Equal(vrouterv1.PhaseFailed), "config %s failed during the outage", name)
		Expect(c.Status.ExecPID).To(BeZero(), "config %s was dispatched to a dead API", name)
	}

	silent.revive()
	revived := time.Now()
	Eventually(func() []string {
		var pending []string
		for _, name := range names {
			if get(name).Status.Phase != vrouterv1.PhaseApplied {
				pending = append(pending, name)
			}
		}
		return pending
	}, 5*time.Minute, 50*time.Millisecond).Should(BeEmpty())
	res.recovered = time.Since(revived)
	return res
}

var _ = Describe("VRouterConfigs on a Proxmox API that stops answering, under a running manager", func() {
	It("applies the config on a working API within about two request timeouts, and recovers the others", func() {
		endpoints := endpoint.NewRegistry(endpoint.Options{
			HoldInitial: time.Second, HoldMax: 4 * time.Second, ProbeLease: 2 * managerRequestTimeout,
		})
		res := runOutage(endpoints)
		report("with the endpoint gate", res)
		for _, d := range []time.Duration{res.dispatched, res.applied, res.reapplied, res.recovered} {
			Expect(d).NotTo(Equal(notReached))
		}
		Expect(res.dispatched).To(BeNumerically("<", 2*managerRequestTimeout+time.Second))
		Expect(res.applied).To(BeNumerically("<", res.dispatched+execPollInterval+time.Second))
		Expect(res.reapplied).To(BeNumerically("<", execPollInterval+2*time.Second))
		// The probe of a target poll comes within the longest hold and its
		// request, and each config continues within one recheck after it.
		Expect(res.recovered).To(BeNumerically("<",
			4*time.Second+managerRequestTimeout+endpointRecheckInterval+execPollInterval+3*time.Second))
	})
})

func report(run string, res outageResult) {
	show := func(d time.Duration) string {
		if d == notReached {
			return "not within " + outageLimit.String()
		}
		return d.Round(time.Millisecond).String()
	}
	_, _ = fmt.Fprintf(GinkgoWriter, "%s: healthy dispatched after %s, applied after %s, "+
		"spec change applied after %s; all %d configs applied %s after the API answered\n", run,
		show(res.dispatched), show(res.applied), show(res.reapplied), len(deadVMIDs)+1, show(res.recovered))
}

// endpointReport returns the reason of the ApplyDeferred condition of c.
func endpointReport(c *vrouterv1.VRouterConfig) string {
	if cond := meta.FindStatusCondition(c.Status.Conditions, vrouterv1.ConditionApplyDeferred); cond != nil {
		return cond.Reason
	}
	return ""
}
