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
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// otherNamespaceVMTarget is an in-cluster KubeVirt target that names a VM of
// another namespace, which provider.New refuses with ErrInvalidTarget.
func otherNamespaceVMTarget() *vrouterv1.VRouterTarget {
	target := localKubeVirtTarget()
	target.Spec.Provider.KubeVirt.Namespace = "other"
	return target
}

// A config whose target provider.New refuses as invalid is Pending with
// Applied=False, reason UnresolvedReference and the error text: no exec, no
// error, no requeue, and no write on the next reconcile. A fix of the target
// spec removes the report.
func TestOnChange_InvalidTargetIsReported(t *testing.T) {
	cfg := appliedLocalConfig()
	cfg.Status.ExecPID = 9
	r, cl := newLocalKubeVirtReconciler(t, cfg, otherNamespaceVMTarget())
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cfg)}

	for i := 1; i <= 2; i++ {
		res, err := r.Reconcile(t.Context(), req)
		if err != nil || res.RequeueAfter != 0 {
			t.Fatalf("reconcile %d = %+v, %v; want no error and no requeue", i, res, err)
		}
	}
	got := fetchConfig(t, cl, "c1")
	cond := meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionApplied)
	if got.Status.Phase != vrouterv1.PhasePending || got.Status.ExecPID != 0 || cond == nil ||
		cond.Status != metav1.ConditionFalse || cond.Reason != vrouterv1.ReasonUnresolvedReference ||
		!strings.Contains(cond.Message, "provider.kubevirt.namespace") {
		t.Fatalf("status %+v, want Pending, no exec, Applied=False/UnresolvedReference naming the namespace", got.Status)
	}
	rv := got.ResourceVersion
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if got := fetchConfig(t, cl, "c1"); got.ResourceVersion != rv {
		t.Fatalf("an unchanged report was written again: resourceVersion %s -> %s", rv, got.ResourceVersion)
	}

	var target vrouterv1.VRouterTarget
	if err := cl.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "r1"}, &target); err != nil {
		t.Fatal(err)
	}
	target.Spec.Provider.KubeVirt.Namespace = ""
	if err := cl.Update(t.Context(), &target); err != nil {
		t.Fatal(err)
	}
	// The VMI does not exist, so the VM counts as stopped and nothing is
	// dispatched; the report goes.
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatalf("reconcile after the fix: %v", err)
	}
	if got := fetchConfig(t, cl, "c1"); hasTargetReport(got) {
		t.Fatalf("status %+v still has the report after the fix", got.Status)
	}
}

// The VRouterTarget controller reports a target that provider.New refuses
// as invalid in its Ready condition, like a refused clusterRef: no poll, no
// requeue, no error, one write; a fix of the spec removes the report.
func TestTargetReconcile_InvalidTargetIsReported(t *testing.T) {
	target := otherNamespaceVMTarget()
	r, cl := newTargetReconciler(t, target)
	r.RestConfig = &rest.Config{Host: "http://127.0.0.1:1"}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(target)}

	var got vrouterv1.VRouterTarget
	var rv string
	for i := 1; i <= 3; i++ {
		res, err := r.Reconcile(t.Context(), req)
		if err != nil || res.RequeueAfter != 0 {
			t.Fatalf("reconcile %d = %+v, %v; want no requeue and no error", i, res, err)
		}
		if err := cl.Get(t.Context(), req.NamespacedName, &got); err != nil {
			t.Fatal(err)
		}
		cond := meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionReady)
		if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != vrouterv1.ReasonUnresolvedReference ||
			!strings.Contains(cond.Message, "provider.kubevirt.namespace") {
			t.Fatalf("reconcile %d: Ready = %+v, want False/UnresolvedReference naming the namespace", i, cond)
		}
		if i > 1 && got.ResourceVersion != rv {
			t.Fatalf("reconcile %d wrote the target again", i)
		}
		rv = got.ResourceVersion
	}

	got.Spec.Provider.KubeVirt.Namespace = ""
	if err := cl.Update(t.Context(), &got); err != nil {
		t.Fatal(err)
	}
	// The fake client does not serve the VMI kind, so the VM state check
	// fails: the poll is tried again later, after the report was removed.
	res, err := r.Reconcile(t.Context(), req)
	if err != nil || res.RequeueAfter != vmRunningPollInterval {
		t.Fatalf("reconcile after the fix = %+v, %v; want a poll later", res, err)
	}
	if err := cl.Get(t.Context(), req.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if cond := meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionReady); cond != nil {
		t.Fatalf("Ready after the fix = %+v, want the report removed", cond)
	}
}
