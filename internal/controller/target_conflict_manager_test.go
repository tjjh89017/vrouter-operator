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
	"net/http/httptest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

var _ = Describe("Two VRouterConfigs for one target under a running manager", func() {
	It("applies only the older one, and applies the younger one after the older one is deleted", func() {
		calls := &guestCallLog{pve: &scriptCountingProxmox{}}
		srv := httptest.NewServer(calls)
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
		Expect((&VRouterConfigReconciler{
			Client: mgr.GetClient(), Scheme: s, RestConfig: cfg, SkipVMIWatch: true,
		}).SetupWithManager(mgr)).To(Succeed())
		Expect((&VRouterBindingReconciler{Client: mgr.GetClient(), Scheme: s}).SetupWithManager(mgr)).To(Succeed())

		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "conflict-"}}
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

		// Created in this order, "a-older" is the older config; in the same
		// second the name decides, with the same result.
		for _, name := range []string{"a-older", "b-younger"} {
			Expect(k8sClient.Create(ctx, &vrouterv1.VRouterConfig{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name},
				Spec: vrouterv1.VRouterConfigSpec{
					TargetRef: vrouterv1.NameRef{Name: "r1"},
					Config:    "system {\n    host-name " + name + "\n}",
				},
			})).To(Succeed())
		}

		get := func(name string) *vrouterv1.VRouterConfig {
			var c vrouterv1.VRouterConfig
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: name}, &c)).To(Succeed())
			return &c
		}
		reason := func(name string) string {
			cond := meta.FindStatusCondition(get(name).Status.Conditions, vrouterv1.ConditionApplied)
			if cond == nil {
				return ""
			}
			return cond.Reason
		}

		Eventually(func() string { return get("a-older").Status.Phase }, 20*time.Second).Should(Equal(vrouterv1.PhaseApplied))
		Eventually(func() string { return reason("b-younger") }, 20*time.Second).Should(Equal(vrouterv1.ReasonTargetConflict))
		Consistently(func() int { return calls.pve.runs() }, 2*time.Second).Should(Equal(1))

		Expect(k8sClient.Delete(ctx, get("a-older"))).To(Succeed())
		Eventually(func() string { return get("b-younger").Status.Phase }, 20*time.Second).Should(Equal(vrouterv1.PhaseApplied))
		Expect(calls.pve.runs()).To(Equal(2))
	})
})
