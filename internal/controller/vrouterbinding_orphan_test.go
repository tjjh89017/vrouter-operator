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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// inNamespace returns a copy of obj that lives in the given namespace.
func inNamespace[T client.Object](obj T, ns string) T {
	c, ok := obj.DeepCopyObject().(T)
	if !ok {
		panic("DeepCopyObject changed the type")
	}
	c.SetNamespace(ns)
	return c
}

func configIn(t *testing.T, cl client.Client, ns, name string) (*vrouterv1.VRouterConfig, bool) {
	t.Helper()
	var cfg vrouterv1.VRouterConfig
	err := cl.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: name}, &cfg)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		t.Fatalf("get VRouterConfig %s/%s: %v", ns, name, err)
	}
	return &cfg, true
}

// orphanFixture creates two bindings with the same name "b" in the namespaces
// "default" and "other". Each binding targets t0 and t1. One reconcile of each
// binding generates its two configs. The returned binding of "default" is
// ready for a reconcile after a change.
func orphanFixture(t *testing.T) (client.Client, *VRouterBindingReconciler, *vrouterv1.VRouterBinding) {
	t.Helper()
	objs := make([]client.Object, 0, 8)
	bindings := map[string]*vrouterv1.VRouterBinding{}
	for _, ns := range []string{"default", "other"} {
		objs = append(objs,
			inNamespace(rolloutTemplate("cfg-"+ns), ns),
			inNamespace(rolloutTarget("t0"), ns),
			inNamespace(rolloutTarget("t1"), ns),
		)
		b := inNamespace(rolloutBinding([]string{"t0", "t1"}, nil), ns)
		// A UID per binding, so that the cleanup tells the owners apart.
		b.UID = types.UID("uid-b-" + ns)
		bindings[ns] = b
		objs = append(objs, b)
	}
	cl, scheme := newRolloutFixture(t, objs...)
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
	for _, ns := range []string{"default", "other"} {
		if _, err := r.onChange(t.Context(), reconcile.Request{}, bindings[ns]); err != nil {
			t.Fatalf("setup reconcile in %s: %v", ns, err)
		}
		for _, tn := range []string{"t0", "t1"} {
			if _, ok := configIn(t, cl, ns, "b."+tn); !ok {
				t.Fatalf("setup: config b.%s in %s was not generated", tn, ns)
			}
		}
	}
	return cl, r, bindings["default"]
}

func keepOnlyTarget(t *testing.T, cl client.Client, b *vrouterv1.VRouterBinding, target string) {
	t.Helper()
	b.Spec.TargetRefs = []vrouterv1.NameRef{{Name: target}}
	if err := cl.Update(t.Context(), b); err != nil {
		t.Fatalf("narrow the targets of the binding: %v", err)
	}
}

// A binding with the same name exists in another namespace. The orphan
// cleanup of one binding must not touch the generated configs of the other.
func TestBindingOrphanCleanup_StaysInBindingNamespace(t *testing.T) {
	cl, r, binding := orphanFixture(t)

	otherBefore := map[string]*vrouterv1.VRouterConfig{}
	for _, tn := range []string{"t0", "t1"} {
		cfg, _ := configIn(t, cl, "other", "b."+tn)
		otherBefore[tn] = cfg
	}

	keepOnlyTarget(t, cl, binding, "t0")
	if _, err := r.onChange(t.Context(), reconcile.Request{}, binding); err != nil {
		t.Fatalf("reconcile after dropping t1: %v", err)
	}

	if _, ok := configIn(t, cl, "default", "b.t1"); ok {
		t.Error("orphan config default/b.t1 was not deleted")
	}
	if _, ok := configIn(t, cl, "default", "b.t0"); !ok {
		t.Error("config default/b.t0 is still desired but was deleted")
	}
	for tn, before := range otherBefore {
		after, ok := configIn(t, cl, "other", "b."+tn)
		if !ok {
			t.Errorf("config other/b.%s of the binding in another namespace was deleted", tn)
			continue
		}
		if after.ResourceVersion != before.ResourceVersion {
			t.Errorf("config other/b.%s was changed: resourceVersion %q, want %q",
				tn, after.ResourceVersion, before.ResourceVersion)
		}
		if after.Spec != before.Spec {
			t.Errorf("config other/b.%s spec = %+v, want %+v", tn, after.Spec, before.Spec)
		}
	}
}

// A config in the same namespace that carries the binding label of another
// binding name belongs to that binding and must stay.
func TestBindingOrphanCleanup_KeepsConfigOfOtherBinding(t *testing.T) {
	cl, r, binding := orphanFixture(t)

	foreign := &vrouterv1.VRouterConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "other-binding.t1",
			Namespace: "default",
			Labels: map[string]string{
				vrouterv1.LabelBinding: "other-binding",
				vrouterv1.LabelTarget:  "t1",
			},
		},
	}
	if err := cl.Create(t.Context(), foreign); err != nil {
		t.Fatalf("create config of another binding: %v", err)
	}

	keepOnlyTarget(t, cl, binding, "t0")
	if _, err := r.onChange(t.Context(), reconcile.Request{}, binding); err != nil {
		t.Fatalf("reconcile after dropping t1: %v", err)
	}

	if _, ok := configIn(t, cl, "default", "b.t1"); ok {
		t.Error("orphan config default/b.t1 was not deleted")
	}
	if _, ok := configIn(t, cl, "default", "other-binding.t1"); !ok {
		t.Error("config of binding other-binding was deleted by the cleanup of binding b")
	}
}
