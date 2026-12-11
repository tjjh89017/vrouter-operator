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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// The VRouterTarget controller decides vmRunning from a cached copy. When
// another writer changed the status since that copy, the write is rejected
// and the newer status stays. The conflict is no reconcile error: the
// target is polled again soon and decides again on a newer copy.
func TestVRouterTargetReconcile_StaleCopyWriteIsRejected(t *testing.T) {
	pve := &syncAPI{uptime: 100000}
	srv := httptest.NewServer(pve)
	t.Cleanup(srv.Close)
	api, scheme := syncFixture(t, srv.URL)
	stopVM(t, api, "r1")
	cache := &staleCache{}
	cache.freeze(t, api, &vrouterv1.VRouterTarget{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "default"}})

	newer := readTarget(t, api, "r1")
	newer.Status.ProxmoxNode = "pve1"
	if err := api.Status().Update(t.Context(), newer); err != nil {
		t.Fatal(err)
	}
	newer = readTarget(t, api, "r1")

	r := &VRouterTargetReconciler{Client: cache.client(api), Scheme: scheme}
	res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(newer)})
	if err != nil || res.RequeueAfter != pollAfterWriteConflict {
		t.Fatalf("reconcile on a stale target copy returned (%+v, %v), want RequeueAfter %v and no error",
			res, err, pollAfterWriteConflict)
	}
	if got := readTarget(t, api, "r1"); got.ResourceVersion != newer.ResourceVersion {
		t.Fatalf("status changed from %+v to %+v: the stale copy wrote it", newer.Status, got.Status)
	}
}

// statusCountingProxmox answers like syncAPI and counts the VM status
// requests, which IsVMRunning makes once per call.
type statusCountingProxmox struct {
	syncAPI
	statusCalls atomic.Int32
}

func (p *statusCountingProxmox) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/status/current") {
		p.statusCalls.Add(1)
	}
	p.syncAPI.ServeHTTP(w, r)
}

var _ = Describe("The VRouterTarget controller under a running manager", func() {
	It("asks the VM state once when its own status write is the only event", func() {
		pve := &statusCountingProxmox{syncAPI: syncAPI{uptime: 100000}}
		srv := httptest.NewServer(pve)
		defer srv.Close()

		s := runtime.NewScheme()
		Expect(corev1.AddToScheme(s)).To(Succeed())
		Expect(vrouterv1.AddToScheme(s)).To(Succeed())
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:     s,
			Metrics:    metricsserver.Options{BindAddress: "0"},
			Controller: config.Controller{SkipNameValidation: new(true)},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect((&VRouterTargetReconciler{Client: mgr.GetClient(), Scheme: s, SkipVMIWatch: true}).SetupWithManager(mgr)).To(Succeed())

		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "target-write-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		objs := []client.Object{
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "pve-creds", Namespace: ns.Name},
				Data: map[string][]byte{
					"api-token-id": []byte("root@pam!test"), "api-token-secret": []byte("secret"),
				},
			},
			&vrouterv1.ProxmoxCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "pve", Namespace: ns.Name},
				Spec: vrouterv1.ProxmoxClusterSpec{
					Endpoints: []string{srv.URL}, CredentialsRef: vrouterv1.SecretReference{Name: "pve-creds"},
				},
			},
			&vrouterv1.VRouterTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: ns.Name},
				Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
					Type:    vrouterv1.ProviderProxmox,
					Proxmox: &vrouterv1.ProxmoxConfig{VMID: 100, ClusterRef: vrouterv1.NameRef{Name: "pve"}},
				}},
			},
		}
		for _, o := range objs {
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
		}

		mgrCtx, mgrCancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- mgr.Start(mgrCtx) }()
		defer func() {
			mgrCancel()
			Eventually(done, 30*time.Second).Should(Receive(BeNil()))
		}()

		Eventually(func() bool {
			var tgt vrouterv1.VRouterTarget
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "r1"}, &tgt)).To(Succeed())
			return tgt.Status.VMRunning
		}, 20*time.Second).Should(BeTrue())
		Consistently(pve.statusCalls.Load, 3*time.Second).Should(Equal(int32(1)))
	})
})
