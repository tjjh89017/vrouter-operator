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
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// No local VMI event announces the start of a VM in a remote KubeVirt
// cluster, so a config of such a stopped VM polls again after the target
// poll interval, and writes nothing meanwhile.
func TestDispatchIfRunning_RemoteVMStoppedPollsAgain(t *testing.T) {
	cfg := appliedLocalConfig()
	r, cl := newFakeReconciler(t, cfg)
	before := fetchConfig(t, cl, "c1").ResourceVersion

	res, err := r.dispatchIfRunning(t.Context(), fetchConfig(t, cl, "c1"), &fakeBootProvider{running: false},
		remoteTarget(vrouterv1.VRouterTargetStatus{}))
	if err != nil || res.RequeueAfter != vmRunningPollInterval {
		t.Fatalf("dispatchIfRunning = %+v, %v; want requeue after %s", res, err, vmRunningPollInterval)
	}
	if got := fetchConfig(t, cl, "c1"); got.ResourceVersion != before || got.Status.Phase != vrouterv1.PhaseApplied {
		t.Fatalf("phase = %q, resourceVersion %s -> %s; want Applied and no write",
			got.Status.Phase, before, got.ResourceVersion)
	}
}

// A config that becomes the active one of its target loses its conflict
// report at once, also when it cannot dispatch yet: its status must no
// longer name a config that is gone. Here the VM of the target is stopped,
// so no dispatch replaces the report.
func TestOnChange_ActiveAgainRemovesConflictReport(t *testing.T) {
	cfg := appliedLocalConfig()
	msg := "VRouterTarget default/r1 is used by the older VRouterConfig default/gone; " +
		"only one VRouterConfig per target is applied"
	cfg.Status.Phase = vrouterv1.PhasePending
	cfg.Status.Message = msg
	cfg.Status.Conditions = []metav1.Condition{{
		Type: vrouterv1.ConditionApplied, Status: metav1.ConditionFalse, Reason: vrouterv1.ReasonTargetConflict,
		Message: msg, ObservedGeneration: 1, LastTransitionTime: metav1.Now(),
	}}
	r, cl := newLocalKubeVirtReconciler(t, cfg, localKubeVirtTarget())

	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cfg)}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got := fetchConfig(t, cl, "c1")
	if cond := meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionApplied); cond != nil ||
		got.Status.Message != "" || got.Status.Phase != vrouterv1.PhasePending {
		t.Fatalf("phase %q, message %q, Applied %+v; want Pending with the conflict report removed",
			got.Status.Phase, got.Status.Message, cond)
	}
}
