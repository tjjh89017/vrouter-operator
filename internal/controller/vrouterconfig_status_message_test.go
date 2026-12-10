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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// The API server rejects a status whose condition message passes 32768
// characters, so a long stderr must not reach the message in full.
var _ = Describe("VRouterConfig status message with a long stderr", func() {
	It("patches a Failed status with a bounded condition message", func(ctx context.Context) {
		cfg := &vrouterv1.VRouterConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "long-stderr", Namespace: "default"},
			Spec:       vrouterv1.VRouterConfigSpec{TargetRef: vrouterv1.NameRef{Name: "r1"}},
		}
		Expect(k8sClient.Create(ctx, cfg)).To(Succeed())
		DeferCleanup(func(ctx context.Context) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, cfg))).To(Succeed())
		})
		cfg.Status = vrouterv1.VRouterConfigStatus{Phase: vrouterv1.PhaseApplying, ExecPID: 42, ObservedGeneration: 1}
		Expect(k8sClient.Status().Update(ctx, cfg)).To(Succeed())

		long := strings.Repeat("e", 100<<10)
		By("checking that the API server rejects the untruncated message")
		rejected := cfg.DeepCopy()
		meta.SetStatusCondition(&rejected.Status.Conditions, metav1.Condition{
			Type: vrouterv1.ConditionApplied, Status: metav1.ConditionFalse, Reason: "ConfigFailed", Message: long,
		})
		Expect(k8sClient.Status().Update(ctx, rejected)).NotTo(Succeed())

		r := &VRouterConfigReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		_, err := r.pollExecStatus(ctx, cfg, fakeOutputProvider{exitCode: 1, stderr: long})
		Expect(err).NotTo(HaveOccurred())

		var got vrouterv1.VRouterConfig
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cfg), &got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(vrouterv1.PhaseFailed))
		cond := meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionApplied)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal("ConfigFailed"))
		Expect(len(cond.Message)).To(BeNumerically("<", 32768))
		Expect(cond.Message).To(ContainSubstring("truncated, 102400 bytes total"))
		Expect(got.Status.Message).To(Equal(cond.Message))
	})
})
