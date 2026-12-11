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
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	kubevirtv1 "kubevirt.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// appliedLocalConfig is a config of the local KubeVirt target r1 whose
// generation 1 is Applied.
func appliedLocalConfig() *vrouterv1.VRouterConfig {
	return &vrouterv1.VRouterConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name: "c1", Namespace: "default", Generation: 1,
			Finalizers: []string{vrouterv1.FinalizerName},
		},
		Spec: vrouterv1.VRouterConfigSpec{TargetRef: vrouterv1.NameRef{Name: "r1"}, Config: "x"},
		Status: vrouterv1.VRouterConfigStatus{
			Phase: vrouterv1.PhaseApplied, ObservedGeneration: 1,
			Conditions: []metav1.Condition{{
				Type: vrouterv1.ConditionApplied, Status: metav1.ConditionTrue, Reason: "ConfigApplied",
				Message: "Configuration applied successfully.", ObservedGeneration: 1,
				LastTransitionTime: metav1.Now(),
			}},
		},
	}
}

func localKubeVirtTarget() *vrouterv1.VRouterTarget {
	return &vrouterv1.VRouterTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "default"},
		Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
			Type:     vrouterv1.ProviderKubeVirt,
			KubeVirt: &vrouterv1.KubeVirtConfig{Name: "vm1"},
		}},
	}
}

// newLocalKubeVirtReconciler builds a config reconciler whose local KubeVirt
// provider reads the VMI from a fake client. The REST config points nowhere:
// a test that reaches a guest call fails.
func newLocalKubeVirtReconciler(t *testing.T, objs ...client.Object) (*VRouterConfigReconciler, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme, vrouterv1.AddToScheme, kubevirtv1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&vrouterv1.VRouterConfig{}, &vrouterv1.VRouterTarget{}).
		WithObjects(objs...).Build()
	return &VRouterConfigReconciler{
		Client: cl, Scheme: scheme, RestConfig: &rest.Config{Host: "http://127.0.0.1:1"},
	}, cl
}

// A local KubeVirt VM that stops has no other trace for the config: no
// reboot time is recorded for such a target. An Applied config must drop to
// Pending at once, so the start of the VM applies it again even when no
// reconcile catches the boot while the router is not ready.
func TestOnChange_LocalVMStopped_ResetsApplied(t *testing.T) {
	r, cl := newLocalKubeVirtReconciler(t, appliedLocalConfig(), localKubeVirtTarget())
	req := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "c1"}}

	res, err := r.Reconcile(t.Context(), req)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if res.RequeueAfter != 0 {
		t.Fatalf("requeue = %v, want none: the VMI watch starts the config again", res.RequeueAfter)
	}
	got := fetchConfig(t, cl, "c1")
	cond := meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionApplied)
	if got.Status.Phase != vrouterv1.PhasePending || cond == nil || cond.Status != metav1.ConditionFalse ||
		cond.Reason != reasonVMNotRunning {
		t.Fatalf("phase = %q, Applied = %+v; want Pending and Applied=False/%s", got.Status.Phase, cond, reasonVMNotRunning)
	}

	// The reset is written once: the next reconcile of the stopped VM
	// writes nothing.
	rv := got.ResourceVersion
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if again := fetchConfig(t, cl, "c1"); again.ResourceVersion != rv {
		t.Fatalf("second reconcile wrote the config again: resourceVersion %s -> %s", rv, again.ResourceVersion)
	}

	// The VM runs again: the generation check sees Pending and dispatches.
	if !dispatchDue(got, localKubeVirtTarget()) {
		t.Fatal("a running VM would not dispatch the reset config")
	}
}

// A Failed config stays Failed when its VM stops: Failed has no automatic
// retry, and the reset is only for a result that was Applied.
func TestOnChange_LocalVMStopped_KeepsFailed(t *testing.T) {
	cfg := appliedLocalConfig()
	cfg.Status.Phase = vrouterv1.PhaseFailed
	cfg.Status.Conditions[0].Status = metav1.ConditionFalse
	cfg.Status.Conditions[0].Reason = "ConfigFailed"
	r, cl := newLocalKubeVirtReconciler(t, cfg, localKubeVirtTarget())
	before := fetchConfig(t, cl, "c1").ResourceVersion

	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cfg)}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got := fetchConfig(t, cl, "c1"); got.ResourceVersion != before || got.Status.Phase != vrouterv1.PhaseFailed {
		t.Fatalf("phase = %q, resourceVersion %s -> %s; want Failed and no write",
			got.Status.Phase, before, got.ResourceVersion)
	}
}

// A stopped VM of a target with reboot detection keeps an Applied config:
// the reboot time of the start forces the one new apply, and a reset to
// Pending would apply a second time.
func TestRunningOrStopped_OtherTargetsKeepApplied(t *testing.T) {
	proxmox := &vrouterv1.VRouterTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "default"},
		Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
			Type: vrouterv1.ProviderProxmox, Proxmox: &vrouterv1.ProxmoxConfig{VMID: 100, ClusterRef: vrouterv1.NameRef{Name: "pve"}},
		}},
	}
	remote := remoteTarget(vrouterv1.VRouterTargetStatus{})
	for name, target := range map[string]*vrouterv1.VRouterTarget{"proxmox": proxmox, "remote KubeVirt": remote} {
		cfg := appliedLocalConfig()
		r, cl := newFakeReconciler(t, cfg)
		if _, err := r.dispatchIfRunning(t.Context(), cfg, &fakeBootProvider{running: false}, target); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := fetchConfig(t, cl, "c1"); got.Status.Phase != vrouterv1.PhaseApplied {
			t.Fatalf("%s: phase = %q, want Applied", name, got.Status.Phase)
		}
	}
}
