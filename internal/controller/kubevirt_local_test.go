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
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubevirtv1 "kubevirt.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider"
)

// errMapper is a RESTMapper whose RESTMapping always fails with err.
type errMapper struct {
	meta.RESTMapper
	err error
}

func (m errMapper) RESTMapping(_ schema.GroupKind, _ ...string) (*meta.RESTMapping, error) {
	return nil, m.err
}

// should return a mapper error other than no-match instead of reporting the
// kind as absent, so a transient API failure does not turn off the watch.
func TestLocalKubeVirtServed_OtherErrorIsReturned(t *testing.T) {
	served, err := LocalKubeVirtServed(errMapper{err: errors.New("connection refused")})
	if err == nil || served {
		t.Fatalf("LocalKubeVirtServed() = %v, %v, want false and an error", served, err)
	}
}

func TestLocalKubeVirtServed_NoMatchIsAbsent(t *testing.T) {
	gvk := kubevirtv1.VirtualMachineInstanceGroupVersionKind
	served, err := LocalKubeVirtServed(errMapper{err: &meta.NoKindMatchError{GroupKind: gvk.GroupKind()}})
	if err != nil || served {
		t.Fatalf("LocalKubeVirtServed() = %v, %v, want false and no error", served, err)
	}
}

var _ = Describe("Manager on a cluster without KubeVirt CRDs", func() {
	It("detects the missing VMI kind, starts with the VMI watch off, and fails a local VMI lookup fast", func() {
		s := runtime.NewScheme()
		Expect(corev1.AddToScheme(s)).To(Succeed())
		Expect(vrouterv1.AddToScheme(s)).To(Succeed())
		Expect(kubevirtv1.AddToScheme(s)).To(Succeed())

		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:     s,
			Metrics:    metricsserver.Options{BindAddress: "0"},
			Controller: config.Controller{CacheSyncTimeout: 10 * time.Second, SkipNameValidation: new(true)},
		})
		Expect(err).NotTo(HaveOccurred())

		served, err := LocalKubeVirtServed(mgr.GetRESTMapper())
		Expect(err).NotTo(HaveOccurred())
		Expect(served).To(BeFalse(), "envtest installs no KubeVirt CRDs")

		Expect((&VRouterTargetReconciler{
			Client: mgr.GetClient(), Scheme: s, RestConfig: cfg, SkipVMIWatch: !served,
		}).SetupWithManager(mgr)).To(Succeed())
		Expect((&VRouterConfigReconciler{
			Client: mgr.GetClient(), Scheme: s, RestConfig: cfg, SkipVMIWatch: !served,
		}).SetupWithManager(mgr)).To(Succeed())

		mgrCtx, mgrCancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- mgr.Start(mgrCtx) }()
		defer func() {
			mgrCancel()
			Eventually(done, 30*time.Second).Should(Receive(BeNil()))
		}()
		Expect(mgr.GetCache().WaitForCacheSync(mgrCtx)).To(BeTrue())
		// A watch on an unserved kind stops the manager after CacheSyncTimeout.
		Consistently(done, 12*time.Second, time.Second).ShouldNot(Receive())

		target := &vrouterv1.VRouterTarget{
			ObjectMeta: metav1.ObjectMeta{Name: "local", Namespace: "default"},
			Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
				Type: vrouterv1.ProviderKubeVirt, KubeVirt: &vrouterv1.KubeVirtConfig{Name: "vm1"},
			}},
		}
		prov, err := provider.New(ctx, target, mgr.GetClient(), provider.Options{RestConfig: cfg})
		Expect(err).NotTo(HaveOccurred())
		callCtx, callCancel := context.WithTimeout(ctx, 5*time.Second)
		defer callCancel()
		start := time.Now()
		_, err = prov.IsVMRunning(callCtx)
		Expect(err).To(HaveOccurred())
		Expect(meta.IsNoMatchError(err)).To(BeTrue(), "got %v", err)
		Expect(time.Since(start)).To(BeNumerically("<", 5*time.Second))
		Expect(client.IgnoreNotFound(err)).To(HaveOccurred(), "a missing kind must not read as a stopped VM")
	})
})
