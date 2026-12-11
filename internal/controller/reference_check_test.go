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
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// crossNamespaceProxmoxTarget is the Proxmox target default/r1 whose
// clusterRef names a ProxmoxCluster of the namespace "other", as the webhook
// would reject it.
func crossNamespaceProxmoxTarget() *vrouterv1.VRouterTarget {
	target := proxmoxTargetR1()
	target.Spec.Provider.Proxmox.ClusterRef.Namespace = "other"
	return target
}

// A config admitted with the webhooks off, or before the rule existed, that
// names a target of another namespace is not applied: it reports the
// reference, makes no provider call, writes once and does not loop.
func TestOnChange_CrossNamespaceTargetRefRefused(t *testing.T) {
	cfg := appliedLocalConfig()
	cfg.Spec.TargetRef.Namespace = "other"
	other := localKubeVirtTarget()
	other.Namespace = "other"
	r, cl := newLocalKubeVirtReconciler(t, cfg, other)

	res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cfg)})
	if err != nil || res.RequeueAfter != 0 {
		t.Fatalf("reconcile = %+v, %v; want no requeue and no error", res, err)
	}
	expectNotApplicable(t, fetchConfig(t, cl, "c1"), vrouterv1.ReasonUnresolvedReference, "other/r1")
	expectQuiet(t, r, cl, "c1")

	// The reference is fixed: the report is removed on the next reconcile.
	got := fetchConfig(t, cl, "c1")
	got.Spec.TargetRef.Namespace = ""
	if err := cl.Update(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	if err := cl.Create(t.Context(), localKubeVirtTarget()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cfg)}); err != nil {
		t.Fatalf("reconcile after the fix: %v", err)
	}
	if cond := meta.FindStatusCondition(fetchConfig(t, cl, "c1").Status.Conditions, vrouterv1.ConditionApplied); cond != nil {
		t.Fatalf("Applied after the fix = %+v, want the report removed", cond)
	}
}

// A refused config does not count in the one-config-per-target rule: an
// older config of another namespace that names default/r1 does not keep the
// config of default from being the active one.
func TestTargetConflict_RefusedConfigIsNotActive(t *testing.T) {
	refused := conflictConfig("refused", 0)
	refused.Namespace = "other"
	refused.Spec.TargetRef.Namespace = "default"
	own := conflictConfig("own", 1)
	r, cl := newFakeReconciler(t, refused, own)

	done, err := r.stopOnTargetConflict(t.Context(), fetchConfig(t, cl, "own"))
	if err != nil || done {
		t.Fatalf("stopOnTargetConflict(own) = %v, %v; want the config of the target's namespace active", done, err)
	}
}

// A config of a target whose clusterRef names another namespace is not
// applied and makes no provider call: the ProxmoxCluster of the other
// namespace holds credentials that this namespace may not use.
func TestOnChange_TargetWithCrossNamespaceClusterRefRefused(t *testing.T) {
	cfg := appliedLocalConfig()
	r, cl := newLocalKubeVirtReconciler(t, cfg, crossNamespaceProxmoxTarget())

	res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cfg)})
	if err != nil || res.RequeueAfter != 0 {
		t.Fatalf("reconcile = %+v, %v; want no requeue and no error", res, err)
	}
	expectNotApplicable(t, fetchConfig(t, cl, "c1"), vrouterv1.ReasonUnresolvedReference, "other/pve")
	expectQuiet(t, r, cl, "c1")
}

// countClusterReads makes r read through a client that counts the reads of a
// ProxmoxCluster: building a Proxmox provider is the only such read of the
// VRouterTarget controller.
func countClusterReads(r *VRouterTargetReconciler, cl client.Client) *int {
	reads := new(int)
	r.Client = interceptor.NewClient(cl.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption) error {
			if _, ok := obj.(*vrouterv1.ProxmoxCluster); ok {
				*reads++
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	return reads
}

// The VRouterTarget controller does not poll a target whose clusterRef names
// another namespace, on any reconcile: it builds no provider from the
// ProxmoxCluster of the other namespace. It reports Ready=False with reason
// UnresolvedReference once, does not requeue, and removes the report when
// the reference is fixed.
func TestTargetReconcile_CrossNamespaceClusterRefRefused(t *testing.T) {
	target := crossNamespaceProxmoxTarget()
	r, cl := newTargetReconciler(t, target)
	reads := countClusterReads(r, cl)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(target)}

	var got vrouterv1.VRouterTarget
	var rv string
	for i := 1; i <= 3; i++ {
		res, err := r.Reconcile(t.Context(), req)
		if err != nil || res.RequeueAfter != 0 {
			t.Fatalf("reconcile %d = %+v, %v; want no requeue and no error", i, res, err)
		}
		if *reads != 0 {
			t.Fatalf("reconcile %d read the ProxmoxCluster %d times, want no provider build", i, *reads)
		}
		if err := cl.Get(t.Context(), req.NamespacedName, &got); err != nil {
			t.Fatal(err)
		}
		cond := meta.FindStatusCondition(got.Status.Conditions, vrouterv1.ConditionReady)
		if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != vrouterv1.ReasonUnresolvedReference ||
			!strings.Contains(cond.Message, "other/pve") || cond.ObservedGeneration != got.Generation {
			t.Fatalf("reconcile %d: Ready = %+v, want False/%s naming other/pve", i, cond, vrouterv1.ReasonUnresolvedReference)
		}
		if i > 1 && got.ResourceVersion != rv {
			t.Fatalf("reconcile %d wrote the target again: resourceVersion %s -> %s", i, rv, got.ResourceVersion)
		}
		rv = got.ResourceVersion
	}

	got.Spec.Provider.Proxmox.ClusterRef.Namespace = ""
	if err := cl.Update(t.Context(), &got); err != nil {
		t.Fatal(err)
	}
	// The ProxmoxCluster does not exist: the provider build fails and the
	// poll is tried again later, after the report was removed.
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

// The ProxmoxCluster controller also writes the status of a target, so a
// conflict of the reference report, or of its removal, is a normal event: it
// is not returned as an error, and the target is reconciled again soon, as
// after a conflict of the poll write.
func TestTargetReconcile_ReferenceReportConflictRetriesSoon(t *testing.T) {
	refused := crossNamespaceProxmoxTarget()
	fixed := proxmoxTargetR1()
	fixed.Status.Conditions = []metav1.Condition{{
		Type: vrouterv1.ConditionReady, Status: metav1.ConditionFalse, Reason: vrouterv1.ReasonUnresolvedReference,
		Message: "old report", LastTransitionTime: metav1.Now(),
	}}
	for name, target := range map[string]*vrouterv1.VRouterTarget{"report": refused, "removal": fixed} {
		r, cl := newTargetReconciler(t, target)
		r.Client = interceptor.NewClient(cl.(client.WithWatch), interceptor.Funcs{
			SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
				return apierrors.NewConflict(schema.GroupResource{Resource: "vroutertargets"}, "r1",
					errors.New("the object has been modified"))
			},
		})
		res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(target)})
		if err != nil || res.RequeueAfter != pollAfterWriteConflict {
			t.Fatalf("%s: reconcile = %+v, %v; want no error and a requeue after %s", name, res, err, pollAfterWriteConflict)
		}
	}
}

// A target event does not queue a ProxmoxCluster of another namespace.
func TestClusterForTarget_SameNamespaceOnly(t *testing.T) {
	r := &ProxmoxClusterReconciler{}
	if got := r.clusterForTarget(t.Context(), crossNamespaceProxmoxTarget()); len(got) != 0 {
		t.Fatalf("clusterForTarget = %v, want none for a clusterRef of another namespace", got)
	}
	got := r.clusterForTarget(t.Context(), proxmoxTargetR1())
	if len(got) != 1 || got[0].Namespace != "default" || got[0].Name != "pve" {
		t.Fatalf("clusterForTarget = %v, want default/pve", got)
	}
}
