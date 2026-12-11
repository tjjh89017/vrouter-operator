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

// envtest runs no garbage collector; the test deletes the config in the way
// as the user would.
var _ = Describe("A VRouterConfig in the way of a binding under a running manager", func() {
	DescribeTable("the binding writes its own config once the config in the way is resolved",
		func(owners []metav1.OwnerReference, resolve string) {
			s := runtime.NewScheme()
			Expect(corev1.AddToScheme(s)).To(Succeed())
			Expect(vrouterv1.AddToScheme(s)).To(Succeed())
			mgr, err := ctrl.NewManager(cfg, ctrl.Options{
				Scheme:     s,
				Metrics:    metricsserver.Options{BindAddress: "0"},
				Controller: config.Controller{SkipNameValidation: new(true)},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect((&VRouterBindingReconciler{Client: mgr.GetClient(), Scheme: s}).SetupWithManager(mgr)).To(Succeed())

			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "in-the-way-"}}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())
			inWay := &vrouterv1.VRouterConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name: "b.t0", Namespace: ns.Name,
					Labels:          map[string]string{vrouterv1.LabelBinding: "b", vrouterv1.LabelTarget: "t0"},
					OwnerReferences: owners,
				},
				Spec: vrouterv1.VRouterConfigSpec{TargetRef: vrouterv1.NameRef{Name: "t0"}, Config: "hand-made"},
			}
			for _, o := range []client.Object{
				inNamespace(rolloutTemplate("cfg"), ns.Name),
				inNamespace(rolloutTarget("t0"), ns.Name),
				inWay,
				inNamespace(rolloutBinding([]string{"t0"}, nil), ns.Name),
			} {
				Expect(k8sClient.Create(ctx, o)).To(Succeed())
			}

			mgrCtx, mgrCancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- mgr.Start(mgrCtx) }()
			defer func() {
				mgrCancel()
				Eventually(done, 30*time.Second).Should(Receive(BeNil()))
			}()

			bindingKey := client.ObjectKey{Namespace: ns.Name, Name: "b"}
			getBinding := func() *vrouterv1.VRouterBinding {
				var b vrouterv1.VRouterBinding
				Expect(k8sClient.Get(ctx, bindingKey, &b)).To(Succeed())
				return &b
			}
			readyReason := func() string {
				cond := meta.FindStatusCondition(getBinding().Status.Conditions, vrouterv1.ConditionReady)
				if cond == nil {
					return ""
				}
				return cond.Reason
			}
			getConfig := func() *vrouterv1.VRouterConfig {
				var c vrouterv1.VRouterConfig
				Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "b.t0"}, &c)).To(Succeed())
				return &c
			}

			uid := getBinding().UID
			if resolve == "taken over" {
				Eventually(func() bool {
					return metav1.IsControlledBy(getConfig(), &vrouterv1.VRouterBinding{ObjectMeta: metav1.ObjectMeta{UID: uid}})
				}, 20*time.Second).Should(BeTrue())
				Eventually(readyReason, 20*time.Second).Should(Equal("ReconcileSucceeded"))
				Expect(getConfig().Spec.Config).To(Equal("cfg"))
				return
			}

			Eventually(readyReason, 20*time.Second).Should(Equal(vrouterv1.ReasonConfigNotControlled))
			// Blocked: no write of the binding or of the config, no loop.
			rv, cfgRV := getBinding().ResourceVersion, getConfig().ResourceVersion
			Consistently(func() string { return getBinding().ResourceVersion }, 2*time.Second).Should(Equal(rv))
			Expect(getConfig().ResourceVersion).To(Equal(cfgRV))

			switch resolve {
			case "deleted":
				Expect(k8sClient.Delete(ctx, getConfig())).To(Succeed())
			case "owner reference set":
				// No other event follows: only the update of the owner
				// reference can queue the binding.
				c := getConfig()
				c.OwnerReferences = []metav1.OwnerReference{{
					APIVersion: vrouterv1.GroupVersion.String(), Kind: "VRouterBinding", Name: "b",
					UID: uid, Controller: new(true), BlockOwnerDeletion: new(true),
				}}
				Expect(k8sClient.Update(ctx, c)).To(Succeed())
			}
			Eventually(func() bool {
				var c vrouterv1.VRouterConfig
				if k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "b.t0"}, &c) != nil {
					return false
				}
				return metav1.IsControlledBy(&c, &vrouterv1.VRouterBinding{ObjectMeta: metav1.ObjectMeta{UID: uid}})
			}, 20*time.Second).Should(BeTrue())
			Eventually(readyReason, 20*time.Second).Should(Equal("ReconcileSucceeded"))
		},
		Entry("a: no controller owner reference, deleted", nil, "deleted"),
		Entry("a: no controller owner reference, owner reference set by hand", nil, "owner reference set"),
		Entry("b: controlled by another kind, deleted", []metav1.OwnerReference{{
			APIVersion: "v1", Kind: "ConfigMap", Name: "keeper", UID: "uid-keeper", Controller: new(true),
		}}, "deleted"),
		Entry("c: controlled by an earlier binding of the same name", []metav1.OwnerReference{{
			APIVersion: vrouterv1.GroupVersion.String(), Kind: "VRouterBinding", Name: "b",
			UID: "uid-b-earlier", Controller: new(true), BlockOwnerDeletion: new(true),
		}}, "taken over"),
	)
})
