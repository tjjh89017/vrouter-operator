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
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/utils/ptr"
	kubevirtv1 "kubevirt.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider"
)

// providerControllerNames are the controllers whose reconciles call a
// provider endpoint. Each runs one worker, so it never has two reconciles in
// flight; the specs fail if that changes without a review of the shared
// provider state.
var providerControllerNames = []string{"vrouterconfig", "vroutertarget", "proxmoxcluster"}

// runningManager is a manager with the VRouterConfig, VRouterTarget and
// ProxmoxCluster controllers, set up by their own SetupWithManager. A sampler
// records the highest number of busy workers per controller.
type runningManager struct {
	cancel  context.CancelFunc
	done    chan error
	stopped chan struct{}

	mu         sync.Mutex
	maxWorkers map[string]float64
}

func startProviderControllers(namespaces []string, kvCache *provider.KubeVirtClientCache) *runningManager {
	GinkgoHelper()
	defaultNamespaces := map[string]cache.Config{}
	for _, ns := range namespaces {
		defaultNamespaces[ns] = cache.Config{}
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 clientgoscheme.Scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Cache:                  cache.Options{DefaultNamespaces: defaultNamespaces},
		// Each spec starts its own manager with the same controller names.
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	Expect(err).NotTo(HaveOccurred())

	Expect((&VRouterConfigReconciler{
		Client: mgr.GetClient(), Scheme: mgr.GetScheme(), RestConfig: mgr.GetConfig(),
		KubeVirtClients: kvCache, SkipVMIWatch: true,
	}).SetupWithManager(mgr)).To(Succeed())
	Expect((&VRouterTargetReconciler{
		Client: mgr.GetClient(), Scheme: mgr.GetScheme(), RestConfig: mgr.GetConfig(),
		KubeVirtClients: kvCache, SkipVMIWatch: true,
	}).SetupWithManager(mgr)).To(Succeed())
	Expect((&ProxmoxClusterReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()}).SetupWithManager(mgr)).To(Succeed())

	mctx, cancel := context.WithCancel(context.Background())
	m := &runningManager{
		cancel:     cancel,
		done:       make(chan error, 1),
		stopped:    make(chan struct{}),
		maxWorkers: map[string]float64{},
	}
	go func() {
		defer GinkgoRecover()
		m.done <- mgr.Start(mctx)
	}()
	go m.sampleWorkers(mctx)
	return m
}

func (m *runningManager) sampleWorkers(ctx context.Context) {
	defer close(m.stopped)
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		for name, v := range controllerGauge("controller_runtime_active_workers") {
			m.mu.Lock()
			if v > m.maxWorkers[name] {
				m.maxWorkers[name] = v
			}
			m.mu.Unlock()
		}
	}
}

func (m *runningManager) busiest(name string) float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.maxWorkers[name]
}

func (m *runningManager) stop() {
	GinkgoHelper()
	m.cancel()
	Eventually(m.done, time.Minute).Should(Receive(BeNil()))
	<-m.stopped
}

// controllerGauge returns the value of a per-controller metric from the
// controller-runtime registry, keyed by controller name.
func controllerGauge(name string) map[string]float64 {
	families, err := ctrlmetrics.Registry.Gather()
	if err != nil {
		return nil
	}
	out := map[string]float64{}
	for _, fam := range families {
		if fam.GetName() != name {
			continue
		}
		for _, metric := range fam.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() != "controller" {
					continue
				}
				switch {
				case metric.GetGauge() != nil:
					out[label.GetValue()] = metric.GetGauge().GetValue()
				case metric.GetCounter() != nil:
					out[label.GetValue()] = metric.GetCounter().GetValue()
				}
			}
		}
	}
	return out
}

func createNamespace(prefix string) string {
	GinkgoHelper()
	name := prefix + "-" + utilrand.String(6)
	Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
	return name
}

func createProxmoxCluster(ns, name string, fake *fakeProxmox) {
	GinkgoHelper()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-creds", Namespace: ns},
		Data: map[string][]byte{
			"api-token-id":     []byte("root@pam!" + name),
			"api-token-secret": []byte("secret"),
		},
	}
	Expect(k8sClient.Create(ctx, secret)).To(Succeed())
	Expect(k8sClient.Create(ctx, &vrouterv1.ProxmoxCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: vrouterv1.ProxmoxClusterSpec{
			Endpoints:        []string{fake.srv.URL},
			CredentialsRef:   vrouterv1.SecretReference{Name: secret.Name},
			SyncInterval:     metav1.Duration{Duration: time.Hour},
			CheckGuestUptime: ptr.To(false),
		},
	})).To(Succeed())
}

func createProxmoxTarget(ns, name, cluster string, vmid int) {
	GinkgoHelper()
	Expect(k8sClient.Create(ctx, &vrouterv1.VRouterTarget{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
			Type:    vrouterv1.ProviderProxmox,
			Proxmox: &vrouterv1.ProxmoxConfig{VMID: vmid, ClusterRef: vrouterv1.NameRef{Name: cluster}},
		}},
	})).To(Succeed())
}

func routerConfigText(hostName string) string {
	return fmt.Sprintf("system {\n    host-name %s\n}", hostName)
}

func createRouterConfig(ns, name, target, hostName string) {
	GinkgoHelper()
	Expect(k8sClient.Create(ctx, &vrouterv1.VRouterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: vrouterv1.VRouterConfigSpec{
			TargetRef: vrouterv1.NameRef{Name: target},
			Config:    routerConfigText(hostName),
		},
	})).To(Succeed())
}

func getRouterConfig(ns, name string) *vrouterv1.VRouterConfig {
	GinkgoHelper()
	var c vrouterv1.VRouterConfig
	Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &c)).To(Succeed())
	return &c
}

// failedWatcher lists the VRouterConfigs of some namespaces every few
// milliseconds and records each one it sees in phase Failed.
type failedWatcher struct {
	cancel context.CancelFunc
	done   chan struct{}
	mu     sync.Mutex
	failed map[string]string
}

func watchForFailedConfigs(namespaces []string) *failedWatcher {
	wctx, cancel := context.WithCancel(context.Background())
	w := &failedWatcher{cancel: cancel, done: make(chan struct{}), failed: map[string]string{}}
	go func() {
		defer close(w.done)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			for _, ns := range namespaces {
				var list vrouterv1.VRouterConfigList
				if err := k8sClient.List(wctx, &list, client.InNamespace(ns)); err != nil {
					continue
				}
				for _, c := range list.Items {
					if c.Status.Phase == vrouterv1.PhaseFailed {
						w.mu.Lock()
						w.failed[ns+"/"+c.Name] = c.Status.Message
						w.mu.Unlock()
					}
				}
			}
			select {
			case <-wctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return w
}

// stop ends the watch and returns the configs seen Failed, with their messages.
func (w *failedWatcher) stop() map[string]string {
	w.cancel()
	<-w.done
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failed
}

// scriptsOf returns the host names of the scripts that a router ran.
func scriptsOf(runs []guestExec) []string {
	out := make([]string, 0, len(runs))
	for _, r := range runs {
		out = append(out, r.script)
	}
	return out
}

// appliedForGeneration reports whether a config is Applied for its current
// generation, with a clean status that names no exec in flight.
func appliedForGeneration(c *vrouterv1.VRouterConfig) bool {
	cond := meta.FindStatusCondition(c.Status.Conditions, vrouterv1.ConditionApplied)
	return c.Status.Phase == vrouterv1.PhaseApplied &&
		c.Status.ObservedGeneration == c.Generation &&
		c.Status.ExecPID == 0 &&
		c.Status.ExecStartedTime == nil &&
		c.Status.Message == "" &&
		cond != nil && cond.Status == metav1.ConditionTrue && cond.ObservedGeneration == c.Generation
}

// remoteKubeconfig returns a kubeconfig with inline credentials for the
// envtest API server, so the remote KubeVirt client cache can build clients.
func remoteKubeconfig() []byte {
	GinkgoHelper()
	kc := clientcmdapi.NewConfig()
	kc.Clusters["envtest"] = &clientcmdapi.Cluster{Server: cfg.Host, CertificateAuthorityData: cfg.CAData}
	kc.AuthInfos["admin"] = &clientcmdapi.AuthInfo{
		ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData, Token: cfg.BearerToken,
	}
	kc.Contexts["envtest"] = &clientcmdapi.Context{Cluster: "envtest", AuthInfo: "admin"}
	kc.CurrentContext = "envtest"
	data, err := clientcmd.Write(*kc)
	Expect(err).NotTo(HaveOccurred())
	return data
}

var _ = Describe("Manager-level reconciles of many resources", func() {
	It("applies 20 configs on 4 Proxmox clusters in 2 namespaces, each only to its own router", func() {
		tracker := newApplyTracker(true)
		vmids := []int{101, 102, 103, 104, 105}
		namespaces := []string{createNamespace("conc-a"), createNamespace("conc-b")}

		type router struct {
			ns, target, config, hostName string
			vmid                         int
			fake                         *fakeProxmox
		}
		routers := make([]router, 0, len(vmids)*2*len(namespaces))
		for _, ns := range namespaces {
			for c := range 2 {
				cluster := fmt.Sprintf("pve-%d", c)
				// Every cluster uses the same VMIDs, as separate Proxmox
				// clusters do, so a request sent to the wrong cluster fails.
				fake := newFakeProxmox(ns+"/"+cluster, fmt.Sprintf("node-%s-%d", ns, c), vmids, tracker)
				DeferCleanup(fake.close)
				createProxmoxCluster(ns, cluster, fake)
				for _, vmid := range vmids {
					r := router{
						ns:       ns,
						target:   fmt.Sprintf("t-%d-%d", c, vmid),
						config:   fmt.Sprintf("cfg-%d-%d", c, vmid),
						hostName: fmt.Sprintf("%s-%d-%d", ns, c, vmid),
						vmid:     vmid,
						fake:     fake,
					}
					createProxmoxTarget(ns, r.target, cluster, vmid)
					createRouterConfig(ns, r.config, r.target, r.hostName)
					routers = append(routers, r)
				}
			}
		}
		Expect(routers).To(HaveLen(20))

		panicsBefore := controllerGauge("controller_runtime_reconcile_panics_total")
		failedSeen := watchForFailedConfigs(namespaces)
		DeferCleanup(failedSeen.stop)
		m := startProviderControllers(namespaces, nil)
		DeferCleanup(m.stop)

		Eventually(func(g Gomega) {
			for _, r := range routers {
				g.Expect(appliedForGeneration(getRouterConfig(r.ns, r.config))).To(BeTrue(), "%s/%s", r.ns, r.config)
			}
		}, 2*time.Minute, 200*time.Millisecond).Should(Succeed())

		Eventually(func(g Gomega) {
			for _, r := range routers {
				var t vrouterv1.VRouterTarget
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: r.ns, Name: r.target}, &t)).To(Succeed())
				g.Expect(t.Status.ProxmoxNode).To(Equal(r.fake.node), "%s/%s", r.ns, r.target)
				g.Expect(t.Status.VMRunning).To(BeTrue(), "%s/%s", r.ns, r.target)
			}
		}, time.Minute, 200*time.Millisecond).Should(Succeed())

		// Later reconciles, such as those that the target status patches
		// start, run while the configs stay Applied. A stale cache read can
		// dispatch one generation a second time, so the number of runs is
		// only logged. Every run must still carry the router's own config.
		Consistently(func(g Gomega) {
			for _, r := range routers {
				g.Expect(appliedForGeneration(getRouterConfig(r.ns, r.config))).To(BeTrue(), "%s/%s", r.ns, r.config)
			}
		}, 2*time.Second, 200*time.Millisecond).Should(Succeed())
		Expect(failedSeen.stop()).To(BeEmpty(), "configs seen in phase Failed")

		for _, r := range routers {
			runs := r.fake.scriptRuns(r.vmid)
			GinkgoWriter.Printf("router %s/%d: %d script runs\n", r.fake.name, r.vmid, len(runs))
			Expect(runs).NotTo(BeEmpty(), "router %s/%d", r.fake.name, r.vmid)
			Expect(scriptsOf(runs)).To(HaveEach(r.hostName), "router %s/%d ran another config's script", r.fake.name, r.vmid)
			Expect(r.fake.fileWrites(r.vmid)).To(HaveEach(r.hostName), "router %s/%d", r.fake.name, r.vmid)
		}

		maxActive, violations := tracker.result()
		Expect(violations).To(BeEmpty())
		Expect(maxActive).To(BeNumerically("<=", 1), "VRouterConfig reconciles that talked to a router at the same time")
		for _, name := range providerControllerNames {
			Expect(m.busiest(name)).To(BeNumerically("<=", 1), name)
			Expect(controllerGauge("controller_runtime_reconcile_panics_total")[name]).To(Equal(panicsBefore[name]), name)
		}
	})

	It("stays consistent when specs, objects and a kubeconfig Secret change while reconciles run", func() {
		tracker := newApplyTracker(true)
		ns := createNamespace("conc-churn")
		vmids := []int{301, 302, 303, 304, 305, 306, 307, 308}
		fake := newFakeProxmox(ns+"/pve", "node-churn", vmids, tracker)
		DeferCleanup(fake.close)
		createProxmoxCluster(ns, "pve", fake)
		for _, vmid := range vmids {
			createProxmoxTarget(ns, fmt.Sprintf("t-%d", vmid), "pve", vmid)
			createRouterConfig(ns, fmt.Sprintf("cfg-%d", vmid), fmt.Sprintf("t-%d", vmid), fmt.Sprintf("h-%d", vmid))
		}

		// Remote KubeVirt targets point at the envtest API server, which does
		// not serve the KubeVirt kinds, so their reconciles fail and retry.
		// They still read the client cache while its Secret changes.
		kubeconfig := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "remote-kubeconfig", Namespace: ns},
			Data:       map[string][]byte{"kubeconfig": remoteKubeconfig()},
		}
		Expect(k8sClient.Create(ctx, kubeconfig)).To(Succeed())
		for i := range 3 {
			Expect(k8sClient.Create(ctx, &vrouterv1.VRouterTarget{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("remote-%d", i), Namespace: ns},
				Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
					Type: vrouterv1.ProviderKubeVirt,
					KubeVirt: &vrouterv1.KubeVirtConfig{
						Name: fmt.Sprintf("vm-%d", i),
						Kubeconfig: &vrouterv1.KubeconfigRef{
							SecretRef: vrouterv1.SecretKeyRef{Name: kubeconfig.Name, Key: "kubeconfig"},
						},
					},
				}},
			})).To(Succeed())
			createRouterConfig(ns, fmt.Sprintf("remote-cfg-%d", i), fmt.Sprintf("remote-%d", i), fmt.Sprintf("remote-%d", i))
		}

		kvScheme := runtime.NewScheme()
		Expect(clientgoscheme.AddToScheme(kvScheme)).To(Succeed())
		Expect(kubevirtv1.AddToScheme(kvScheme)).To(Succeed())
		panicsBefore := controllerGauge("controller_runtime_reconcile_panics_total")
		failedSeen := watchForFailedConfigs([]string{ns})
		DeferCleanup(failedSeen.stop)
		m := startProviderControllers([]string{ns}, provider.NewKubeVirtClientCache(kvScheme))
		DeferCleanup(m.stop)

		// Wait until the first configs dispatch, so the churn below meets
		// reconciles in every state: not started, applying and applied.
		Eventually(func() int {
			n := 0
			for _, vmid := range vmids {
				n += len(fake.scriptRuns(vmid))
			}
			return n
		}, time.Minute, 10*time.Millisecond).Should(BeNumerically(">=", 2))

		for _, vmid := range vmids[:3] {
			Eventually(func() error {
				c := getRouterConfig(ns, fmt.Sprintf("cfg-%d", vmid))
				c.Spec.Config = routerConfigText(fmt.Sprintf("h-%d-v2", vmid))
				return k8sClient.Update(ctx, c)
			}).Should(Succeed())
		}
		for _, vmid := range vmids[3:5] {
			Expect(k8sClient.Delete(ctx, getRouterConfig(ns, fmt.Sprintf("cfg-%d", vmid)))).To(Succeed())
		}
		for _, vmid := range vmids[5:7] {
			Expect(k8sClient.Delete(ctx, &vrouterv1.VRouterTarget{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("t-%d", vmid), Namespace: ns},
			})).To(Succeed())
		}
		for i := range 5 {
			Eventually(func() error {
				var s corev1.Secret
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(kubeconfig), &s); err != nil {
					return err
				}
				s.Annotations = map[string]string{"rotation": fmt.Sprint(i)}
				return k8sClient.Update(ctx, &s)
			}).Should(Succeed())
			time.Sleep(50 * time.Millisecond)
		}
		Expect(k8sClient.Delete(ctx, getRouterConfig(ns, "remote-cfg-0"))).To(Succeed())
		Expect(k8sClient.Delete(ctx, &vrouterv1.VRouterTarget{
			ObjectMeta: metav1.ObjectMeta{Name: "remote-1", Namespace: ns},
		})).To(Succeed())

		By("checking that the updated configs apply their new generation")
		Eventually(func(g Gomega) {
			for _, vmid := range vmids[:3] {
				c := getRouterConfig(ns, fmt.Sprintf("cfg-%d", vmid))
				g.Expect(c.Generation).To(BeEquivalentTo(2))
				g.Expect(appliedForGeneration(c)).To(BeTrue(), c.Name)
				runs := fake.scriptRuns(vmid)
				g.Expect(runs).NotTo(BeEmpty())
				g.Expect(runs[len(runs)-1].script).To(Equal(fmt.Sprintf("h-%d-v2", vmid)), c.Name)
			}
		}, time.Minute, 200*time.Millisecond).Should(Succeed())
		for _, vmid := range vmids[:3] {
			own := []string{fmt.Sprintf("h-%d", vmid), fmt.Sprintf("h-%d-v2", vmid)}
			runs := fake.scriptRuns(vmid)
			GinkgoWriter.Printf("router %d: %d script runs %v\n", vmid, len(runs), scriptsOf(runs))
			Expect(scriptsOf(runs)).To(HaveEach(BeElementOf(own)), "router %d ran another config's script", vmid)
			Expect(fake.fileWrites(vmid)).To(HaveEach(BeElementOf(own)), "router %d", vmid)
		}

		By("checking that an untouched config applies its own script")
		Eventually(func(g Gomega) {
			g.Expect(appliedForGeneration(getRouterConfig(ns, "cfg-308"))).To(BeTrue())
		}, time.Minute, 200*time.Millisecond).Should(Succeed())
		runs308 := fake.scriptRuns(308)
		GinkgoWriter.Printf("router 308: %d script runs\n", len(runs308))
		Expect(runs308).NotTo(BeEmpty())
		Expect(scriptsOf(runs308)).To(HaveEach("h-308"))
		Expect(fake.fileWrites(308)).To(HaveEach("h-308"))

		By("checking that no finalizer hangs")
		remaining := make([]string, 0, 4)
		for _, vmid := range vmids[5:7] {
			remaining = append(remaining, fmt.Sprintf("cfg-%d", vmid))
		}
		remaining = append(remaining, "remote-cfg-1", "remote-cfg-2")
		for _, name := range remaining {
			Expect(k8sClient.Delete(ctx, getRouterConfig(ns, name))).To(Succeed())
		}
		gone := append([]string{"remote-cfg-0"}, remaining...)
		for _, vmid := range vmids[3:5] {
			gone = append(gone, fmt.Sprintf("cfg-%d", vmid))
		}
		Eventually(func(g Gomega) {
			for _, name := range gone {
				err := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &vrouterv1.VRouterConfig{})
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%s: %v", name, err)
			}
		}, time.Minute, 200*time.Millisecond).Should(Succeed())

		Expect(failedSeen.stop()).To(BeEmpty(), "configs seen in phase Failed")
		maxActive, violations := tracker.result()
		Expect(violations).To(BeEmpty())
		Expect(maxActive).To(BeNumerically("<=", 1), "VRouterConfig reconciles that talked to a router at the same time")
		for _, name := range providerControllerNames {
			Expect(controllerGauge("controller_runtime_reconcile_panics_total")[name]).To(Equal(panicsBefore[name]), name)
			Expect(m.busiest(name)).To(BeNumerically("<=", 1), name)
		}
	})
})
