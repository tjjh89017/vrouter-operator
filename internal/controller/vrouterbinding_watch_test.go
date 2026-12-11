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
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// The watch predicate passes a change of the controller owner reference and
// still drops the updates that the binding makes to its own configs.
func TestTargetUseChanged_ControllerOwnerReference(t *testing.T) {
	base := configOf("b.t0", "t0", bindingOwner("b", ownedBindingUID), handMadeSpec("t0"))
	cases := []struct {
		name   string
		change func(c *vrouterv1.VRouterConfig)
		want   bool
	}{
		{"spec and labels written by the binding", func(c *vrouterv1.VRouterConfig) {
			c.Spec.Config = "new"
			c.Labels["extra"] = "x"
		}, false},
		{"non-controller owner reference added", func(c *vrouterv1.VRouterConfig) {
			c.OwnerReferences = append(c.OwnerReferences, metav1.OwnerReference{
				APIVersion: "v1", Kind: "ConfigMap", Name: "cm", UID: "uid-cm",
			})
		}, false},
		{"controller owner reference removed", func(c *vrouterv1.VRouterConfig) { c.OwnerReferences = nil }, true},
		{"controller owner reference changed to another UID", func(c *vrouterv1.VRouterConfig) {
			c.OwnerReferences = bindingOwner("b", "uid-b-earlier")
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			newCfg := base.DeepCopy()
			tc.change(newCfg)
			if got := targetUseChanged.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: newCfg}); got != tc.want {
				t.Errorf("predicate = %v, want %v", got, tc.want)
			}
		})
	}
	withoutOwner := configOf("b.t0", "t0", nil, handMadeSpec("t0"))
	adopted := withoutOwner.DeepCopy()
	adopted.OwnerReferences = bindingOwner("b", ownedBindingUID)
	if !targetUseChanged.Update(event.UpdateEvent{ObjectOld: withoutOwner, ObjectNew: adopted}) {
		t.Error("the update that sets a controller owner reference is dropped")
	}
}

// A config of another binding on the same target maps to the binding whose
// config uses that target, for the target conflict report.
func TestBindingsForConfig_MapsBindingOnSameTarget(t *testing.T) {
	binding := ownedBinding([]string{"t0"}, nil)
	cl, scheme := newRolloutFixture(t, rolloutTemplate("cfg"), rolloutTarget("t0"), binding)
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
	if _, err := r.onChange(t.Context(), reconcile.Request{}, binding); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	newcomer := configOf("z.t0", "t0", bindingOwner("z", "uid-z"), handMadeSpec("t0"))
	createObject(t, cl, newcomer)

	want := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "b"}}
	if reqs := r.bindingsForConfig(t.Context(), newcomer); !slices.Contains(reqs, want) {
		t.Fatalf("the create event of z.t0 queues %v, want it to contain %v", reqs, want)
	}
}
