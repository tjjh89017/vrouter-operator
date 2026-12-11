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
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// ownedBindingUID is the UID of binding "b" in these tests. The fake client
// sets no UID, and an empty UID on both sides would make every owner check
// pass, so each test binding gets one.
const ownedBindingUID = types.UID("uid-b-current")

func ownedBinding(targets []string, rollout *vrouterv1.RolloutSpec) *vrouterv1.VRouterBinding {
	b := rolloutBinding(targets, rollout)
	b.UID = ownedBindingUID
	return b
}

// earlierBindingOwner names an earlier binding "b" that is gone.
func earlierBindingOwner() []metav1.OwnerReference {
	return bindingOwner("b", "uid-b-earlier")
}

// refusedCase is a VRouterConfig that binding "b" may not write.
type refusedCase struct {
	name   string
	owners []metav1.OwnerReference
	// message holds parts of the Ready message for this case.
	message []string
}

func refusedCases() []refusedCase {
	return []refusedCase{
		{
			name: "a no controller owner reference",
			message: []string{"it has no controller owner reference", "Delete it", "the router gets one apply",
				"kind VRouterBinding, name b, uid uid-b-current, controller true"},
		},
		{
			name: "b controlled by another kind",
			owners: []metav1.OwnerReference{{
				APIVersion: "v1", Kind: "ConfigMap", Name: "keeper", UID: "uid-keeper", Controller: new(true),
			}},
			message: []string{`it is controlled by ConfigMap "keeper"`, "Delete it", vrouterv1.LabelBinding},
		},
		{
			// Only a VRouterBinding of the same name is taken over, not
			// another kind of the same API group with that name.
			name: "b controlled by another kind of the API group with the binding's name",
			owners: []metav1.OwnerReference{{
				APIVersion: vrouterv1.GroupVersion.String(), Kind: "VRouterParams", Name: "b",
				UID: "uid-params-b", Controller: new(true),
			}},
			message: []string{`it is controlled by VRouterParams "b"`, "Delete it"},
		},
		{
			name: "b controlled by a VRouterBinding of another API group with the binding's name",
			owners: []metav1.OwnerReference{{
				APIVersion: "example.com/v1", Kind: "VRouterBinding", Name: "b",
				UID: "uid-example-b", Controller: new(true),
			}},
			message: []string{`it is controlled by VRouterBinding "b"`, "Delete it"},
		},
		{
			// Binding "b.t0" with target "x" and binding "b" with target
			// "t0.x" both generate "b.t0.x", so another binding can control
			// a config with a name that binding "b" generates.
			name:    "b controlled by another binding with a colliding generated name",
			owners:  bindingOwner("b.t0", "uid-b-t0"),
			message: []string{`it is controlled by VRouterBinding "b.t0"`, "Rename one of the two bindings"},
		},
	}
}

// configOf builds a VRouterConfig named name in "default" with the labels of
// binding "b" for target, the given owner references and spec.
func configOf(name, target string, owners []metav1.OwnerReference, spec vrouterv1.VRouterConfigSpec) *vrouterv1.VRouterConfig {
	return &vrouterv1.VRouterConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels: map[string]string{
				vrouterv1.LabelBinding: "b",
				vrouterv1.LabelTarget:  target,
			},
			OwnerReferences: owners,
		},
		Spec: spec,
	}
}

// handMadeSpec is a spec that the binding never renders.
func handMadeSpec(target string) vrouterv1.VRouterConfigSpec {
	return vrouterv1.VRouterConfigSpec{TargetRef: vrouterv1.NameRef{Name: target}, Config: "hand-made"}
}

// desiredSpec returns the spec that binding renders for target.
func desiredSpec(t *testing.T, r *VRouterBindingReconciler, binding *vrouterv1.VRouterBinding, target string) vrouterv1.VRouterConfigSpec {
	t.Helper()
	desired, err := r.renderAll(t.Context(), binding)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, d := range desired {
		if d.Target.Name == target {
			return d.Spec
		}
	}
	t.Fatalf("no desired config for target %s", target)
	return vrouterv1.VRouterConfigSpec{}
}

func createObject(t *testing.T, cl client.Client, obj client.Object) {
	t.Helper()
	if err := cl.Create(t.Context(), obj); err != nil {
		t.Fatalf("create %s: %v", obj.GetName(), err)
	}
}

// assertUnchanged fails when the config named before.Name differs from before
// in resourceVersion, spec or owner references.
func assertUnchanged(t *testing.T, cl client.Client, before *vrouterv1.VRouterConfig) {
	t.Helper()
	after, ok := configIn(t, cl, before.Namespace, before.Name)
	if !ok {
		t.Fatalf("config %s was deleted", before.Name)
	}
	if after.ResourceVersion != before.ResourceVersion {
		t.Errorf("config %s was written: resourceVersion %q, want %q", before.Name, after.ResourceVersion, before.ResourceVersion)
	}
	if !equality.Semantic.DeepEqual(after.Spec, before.Spec) {
		t.Errorf("config %s spec = %+v, want %+v", before.Name, after.Spec, before.Spec)
	}
	if !equality.Semantic.DeepEqual(after.OwnerReferences, before.OwnerReferences) {
		t.Errorf("config %s owner references = %+v, want %+v", before.Name, after.OwnerReferences, before.OwnerReferences)
	}
}

func assertNotControlledReady(t *testing.T, binding *vrouterv1.VRouterBinding, cfgName string, parts []string) {
	t.Helper()
	cond := readyCondition(binding)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != vrouterv1.ReasonConfigNotControlled {
		t.Fatalf("Ready = %+v, want False/%s", cond, vrouterv1.ReasonConfigNotControlled)
	}
	for _, part := range append([]string{`"` + cfgName + `"`}, parts...) {
		if !strings.Contains(cond.Message, part) {
			t.Errorf("Ready message = %q, want it to contain %q", cond.Message, part)
		}
	}
}

func assertControlledByBinding(t *testing.T, cl client.Client, name string) *vrouterv1.VRouterConfig {
	t.Helper()
	cfg, ok := configIn(t, cl, "default", name)
	if !ok {
		t.Fatalf("config %s was not written", name)
	}
	if owner := metav1.GetControllerOf(cfg); owner == nil || owner.UID != ownedBindingUID {
		t.Fatalf("config %s controller = %+v, want UID %s", name, owner, ownedBindingUID)
	}
	return cfg
}

func assertNoRequeue(t *testing.T, res ctrl.Result, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if res != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue", res)
	}
}

// The orphan cleanup leaves a config with the binding label and a name that
// is not desired when the binding may not write it; an orphan that the binding
// controls is deleted.
func TestBindingOrphanCleanup_KeepsConfigsNotControlled(t *testing.T) {
	for _, tc := range refusedCases() {
		t.Run(tc.name, func(t *testing.T) {
			binding := ownedBinding([]string{"t0"}, nil)
			ownOrphan := configOf("b.dropped", "dropped", bindingOwner("b", ownedBindingUID), handMadeSpec("dropped"))
			cl, scheme := newRolloutFixture(t, rolloutTemplate("cfg"), rolloutTarget("t0"), binding, ownOrphan)
			r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
			foreign := configOf("b.other", "other", tc.owners, handMadeSpec("other"))
			createObject(t, cl, foreign)

			if _, err := r.onChange(t.Context(), reconcile.Request{}, binding); err != nil {
				t.Fatalf("reconcile: %v", err)
			}

			assertUnchanged(t, cl, foreign)
			if _, ok := configIn(t, cl, "default", "b.dropped"); ok {
				t.Error("orphan config b.dropped that the binding controls was not deleted")
			}
		})
	}
}

// A config of an earlier binding of the same name that is not desired is an
// orphan like one of the binding itself.
func TestBindingOrphanCleanup_DeletesConfigOfEarlierBinding(t *testing.T) {
	binding := ownedBinding([]string{"t0"}, nil)
	earlier := configOf("b.dropped", "dropped", earlierBindingOwner(), handMadeSpec("dropped"))
	cl, scheme := newRolloutFixture(t, rolloutTemplate("cfg"), rolloutTarget("t0"), binding, earlier)
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}

	if _, err := r.onChange(t.Context(), reconcile.Request{}, binding); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if _, ok := configIn(t, cl, "default", "b.dropped"); ok {
		t.Error("orphan config b.dropped of the earlier binding b was not deleted")
	}
}

// Mode Disabled: the binding writes nothing to a config with a desired name
// that it may not write, still writes its other configs, and reports the
// config in Ready without a requeue and without an error.
func TestBindingWrite_Disabled_SkipsConfigNotControlled(t *testing.T) {
	for _, tc := range refusedCases() {
		t.Run(tc.name, func(t *testing.T) {
			binding := ownedBinding([]string{"t0", "t1"}, nil)
			foreign := configOf("b.t0", "t0", tc.owners, handMadeSpec("t0"))
			cl, scheme := newRolloutFixture(t, rolloutTemplate("cfg"), rolloutTarget("t0"), rolloutTarget("t1"), binding, foreign)
			r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
			before, _ := configIn(t, cl, "default", "b.t0")

			res, err := r.onChange(t.Context(), reconcile.Request{}, binding)
			assertNoRequeue(t, res, err)
			assertUnchanged(t, cl, before)
			assertControlledByBinding(t, cl, "b.t1")
			assertNotControlledReady(t, binding, "b.t0", tc.message)

			// A second reconcile with nothing new writes nothing: no loop.
			rv := binding.ResourceVersion
			res, err = r.onChange(t.Context(), reconcile.Request{}, binding)
			assertNoRequeue(t, res, err)
			if binding.ResourceVersion != rv {
				t.Errorf("second reconcile wrote the binding: resourceVersion %q, want %q", binding.ResourceVersion, rv)
			}
			assertUnchanged(t, cl, before)
		})
	}
}

// Mode FixedInterval: the walk stops before a config that the binding may not
// write, even when its spec already matches the render, and does not move its
// frontier past it.
func TestBindingWrite_FixedInterval_StopsAtConfigNotControlled(t *testing.T) {
	rollout := &vrouterv1.RolloutSpec{
		Mode:         vrouterv1.RolloutModeFixedInterval,
		WaitInterval: metav1.Duration{Duration: time.Minute},
	}
	for _, tc := range refusedCases() {
		for _, matching := range []bool{true, false} {
			name := tc.name + "/other spec"
			if matching {
				name = tc.name + "/matching spec"
			}
			t.Run(name, func(t *testing.T) {
				binding := ownedBinding([]string{"t0", "t1", "t2"}, rollout)
				cl, scheme := newRolloutFixture(t, rolloutTemplate("cfg"),
					rolloutTarget("t0"), rolloutTarget("t1"), rolloutTarget("t2"), binding)
				r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
				spec := handMadeSpec("t1")
				if matching {
					spec = desiredSpec(t, r, binding, "t1")
				}
				createObject(t, cl, configOf("b.t1", "t1", tc.owners, spec))
				before, _ := configIn(t, cl, "default", "b.t1")

				if _, err := r.onChange(t.Context(), reconcile.Request{}, binding); err != nil {
					t.Fatalf("first reconcile: %v", err)
				}
				assertControlledByBinding(t, cl, "b.t0")

				for i := range 2 {
					backdateFrontier(t, cl, binding, 2*time.Minute)
					rv := binding.ResourceVersion
					res, err := r.onChange(t.Context(), reconcile.Request{}, binding)
					assertNoRequeue(t, res, err)
					// Once reported, a blocked walk writes nothing, not even a
					// stamp that it takes back: each binding write is an event
					// that would start the walk again.
					if i == 1 && binding.ResourceVersion != rv {
						t.Errorf("blocked reconcile wrote the binding: resourceVersion %q, want %q", binding.ResourceVersion, rv)
					}
					if f := binding.Status.Rollout; f == nil || f.LastUpdatedTarget != "t0" {
						t.Errorf("frontier = %+v, want t0", f)
					}
					if _, ok := getConfig(t, cl, "t2"); ok {
						t.Error("config b.t2 was written past the config that the binding may not write")
					}
					assertUnchanged(t, cl, before)
					assertNotControlledReady(t, binding, "b.t1", tc.message)
				}
			})
		}
	}
}

// Mode WaitForApplied: a Failed config that the binding may not write does not
// halt the rollout as a Failed config of the binding would; the walk reports
// it as not controlled.
func TestBindingWrite_WaitForApplied_FailedConfigNotControlledIsNoHalt(t *testing.T) {
	tc := refusedCases()[0]
	binding := ownedBinding([]string{"t0"}, &vrouterv1.RolloutSpec{Mode: vrouterv1.RolloutModeWaitForApplied})
	cl, scheme := newRolloutFixture(t, rolloutTemplate("cfg"), rolloutTarget("t0"), binding)
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
	createObject(t, cl, configOf("b.t0", "t0", tc.owners, desiredSpec(t, r, binding, "t0")))
	var cfg vrouterv1.VRouterConfig
	if err := cl.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "b.t0"}, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Status.Phase = vrouterv1.PhaseFailed
	cfg.Status.Conditions = []metav1.Condition{{
		Type: vrouterv1.ConditionApplied, Status: metav1.ConditionFalse, Reason: "ApplyFailed",
		ObservedGeneration: cfg.Generation, LastTransitionTime: metav1.Now(),
	}}
	if err := cl.Status().Update(t.Context(), &cfg); err != nil {
		t.Fatal(err)
	}
	before, _ := configIn(t, cl, "default", "b.t0")

	res, err := r.onChange(t.Context(), reconcile.Request{}, binding)
	assertNoRequeue(t, res, err)
	assertUnchanged(t, cl, before)
	assertNotControlledReady(t, binding, "b.t0", tc.message)
}

// A config of an earlier binding of the same name (deleted and created again,
// or restored from a backup) is taken over in every mode. With a matching
// spec the rollout walk writes only the owner reference: no stamp, so no
// wait, and the spec stays the same, so the router gets no apply.
func TestBindingWrite_TakesOverConfigOfEarlierBinding(t *testing.T) {
	modes := []*vrouterv1.RolloutSpec{
		nil,
		{Mode: vrouterv1.RolloutModeFixedInterval, WaitInterval: metav1.Duration{Duration: time.Minute}},
		{Mode: vrouterv1.RolloutModeWaitForApplied},
	}
	for _, mode := range modes {
		for _, matching := range []bool{true, false} {
			name := mode.EffectiveMode() + "/other spec"
			if matching {
				name = mode.EffectiveMode() + "/matching spec"
			}
			t.Run(name, func(t *testing.T) {
				binding := ownedBinding([]string{"t0"}, mode)
				cl, scheme := newRolloutFixture(t, rolloutTemplate("cfg"), rolloutTarget("t0"), binding)
				r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
				want := desiredSpec(t, r, binding, "t0")
				spec := handMadeSpec("t0")
				if matching {
					spec = want
				}
				createObject(t, cl, configOf("b.t0", "t0", earlierBindingOwner(), spec))

				if _, err := r.onChange(t.Context(), reconcile.Request{}, binding); err != nil {
					t.Fatalf("reconcile: %v", err)
				}
				cfg := assertControlledByBinding(t, cl, "b.t0")
				if !equality.Semantic.DeepEqual(cfg.Spec, want) {
					t.Errorf("config b.t0 spec = %+v, want %+v", cfg.Spec, want)
				}
				if len(cfg.OwnerReferences) != 1 {
					t.Errorf("config b.t0 owner references = %+v, want only the binding", cfg.OwnerReferences)
				}
				if cond := readyCondition(binding); cond != nil && cond.Reason == vrouterv1.ReasonConfigNotControlled {
					t.Errorf("Ready = %+v after the takeover", cond)
				}
				if matching && binding.Status.Rollout != nil {
					t.Errorf("frontier = %+v, want none: a takeover of a matching config is no rollout step",
						binding.Status.Rollout)
				}
			})
		}
	}
}

// A config of an earlier binding that is being deleted is not taken over; its
// delete event queues the binding, which then creates its own config.
func TestBindingWrite_EarlierBindingConfigBeingDeletedIsCreatedAgain(t *testing.T) {
	binding := ownedBinding([]string{"t0"}, nil)
	deleting := configOf("b.t0", "t0", earlierBindingOwner(), handMadeSpec("t0"))
	deleting.Finalizers = []string{vrouterv1.FinalizerName}
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	cl, scheme := newRolloutFixture(t, rolloutTemplate("cfg"), rolloutTarget("t0"), binding, deleting)
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
	before, _ := configIn(t, cl, "default", "b.t0")

	res, err := r.onChange(t.Context(), reconcile.Request{}, binding)
	assertNoRequeue(t, res, err)
	assertUnchanged(t, cl, before)
	assertNotControlledReady(t, binding, "b.t0", []string{"it is being deleted"})

	want := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "b"}}
	if reqs := r.bindingsForConfig(t.Context(), before); !slices.Contains(reqs, want) {
		t.Fatalf("an event of b.t0 queues %v, want %v", reqs, want)
	}
	before.Finalizers = nil
	if err := cl.Update(t.Context(), before); err != nil {
		t.Fatalf("drop the finalizer as the config controller does: %v", err)
	}
	if _, ok := configIn(t, cl, "default", "b.t0"); ok {
		t.Fatal("config b.t0 still exists after its last finalizer was dropped")
	}

	if _, err := r.onChange(t.Context(), reconcile.Request{}, binding); err != nil {
		t.Fatalf("reconcile after the delete: %v", err)
	}
	assertControlledByBinding(t, cl, "b.t0")
}

// The configs that `kubectl delete --cascade=orphan` of a binding leaves keep
// the label and the spec, without an owner. A new binding of the same name
// does not take them over; once a user sets the controller owner reference,
// the update event passes the watch predicate and the binding writes them
// again, also a later template change.
func TestBindingWrite_OrphanedConfigsTakenOverAfterOwnerReferenceIsSet(t *testing.T) {
	binding := ownedBinding([]string{"t0", "t1"}, nil)
	cl, scheme := newRolloutFixture(t, rolloutTemplate("cfg"), rolloutTarget("t0"), rolloutTarget("t1"), binding)
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
	for _, tn := range []string{"t0", "t1"} {
		createObject(t, cl, configOf("b."+tn, tn, nil, desiredSpec(t, r, binding, tn)))
	}
	res, err := r.onChange(t.Context(), reconcile.Request{}, binding)
	assertNoRequeue(t, res, err)
	assertNotControlledReady(t, binding, "b.t0", refusedCases()[0].message)

	for _, tn := range []string{"t0", "t1"} {
		old, _ := configIn(t, cl, "default", "b."+tn)
		adopted := old.DeepCopy()
		adopted.OwnerReferences = bindingOwner("b", ownedBindingUID)
		if !targetUseChanged.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: adopted}) {
			t.Fatalf("the update that sets the controller owner reference of b.%s is dropped by the predicate", tn)
		}
		if err := cl.Update(t.Context(), adopted); err != nil {
			t.Fatal(err)
		}
	}

	var tmpl vrouterv1.VRouterTemplate
	if err := cl.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "tmpl"}, &tmpl); err != nil {
		t.Fatal(err)
	}
	tmpl.Spec.Config = "cfg-v2"
	if err := cl.Update(t.Context(), &tmpl); err != nil {
		t.Fatal(err)
	}
	if _, err := r.onChange(t.Context(), reconcile.Request{}, binding); err != nil {
		t.Fatalf("reconcile after the owner references were set: %v", err)
	}
	for _, tn := range []string{"t0", "t1"} {
		if cfg := assertControlledByBinding(t, cl, "b."+tn); cfg.Spec.Config != "cfg-v2" {
			t.Errorf("config b.%s config = %q, want the new render", tn, cfg.Spec.Config)
		}
	}
	if cond := readyCondition(binding); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("Ready = %+v, want True", cond)
	}
}

// Two bindings whose generated names collide ("a.b" with target "c" and "a"
// with target "b.c") settle: the first writer keeps the config, the other
// binding reports it, and further reconciles write nothing.
func TestBinding_CollidingGeneratedNamesSettle(t *testing.T) {
	mk := func(name string, uid types.UID, target string) *vrouterv1.VRouterBinding {
		b := rolloutBinding([]string{target}, nil)
		b.Name, b.UID = name, uid
		return b
	}
	ab, a := mk("a.b", "uid-ab", "c"), mk("a", "uid-a", "b.c")
	cl, scheme := newRolloutFixture(t, rolloutTemplate("cfg"), rolloutTarget("c"), rolloutTarget("b.c"), ab, a)
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
	reconcileBoth := func() {
		t.Helper()
		for _, b := range []*vrouterv1.VRouterBinding{ab, a} {
			if _, err := r.onChange(t.Context(), reconcile.Request{}, b); err != nil {
				t.Fatalf("reconcile %s: %v", b.Name, err)
			}
		}
	}
	reconcileBoth()
	cfg, _ := configIn(t, cl, "default", "a.b.c")
	rv, rvAB, rvA := cfg.ResourceVersion, ab.ResourceVersion, a.ResourceVersion
	for range 5 {
		reconcileBoth()
	}
	after, _ := configIn(t, cl, "default", "a.b.c")
	if after.ResourceVersion != rv || ab.ResourceVersion != rvAB || a.ResourceVersion != rvA {
		t.Errorf("not settled: config %s->%s, binding a.b %s->%s, binding a %s->%s",
			rv, after.ResourceVersion, rvAB, ab.ResourceVersion, rvA, a.ResourceVersion)
	}
	if owner := metav1.GetControllerOf(after); owner == nil || owner.UID != "uid-ab" {
		t.Errorf("a.b.c controller = %+v, want binding a.b", owner)
	}
	assertNotControlledReady(t, a, "a.b.c", []string{`VRouterBinding "a.b"`, "Rename one of the two bindings"})
}

// refusedWriteFixture builds binding "b" in mode FixedInterval with targets t0
// and t1 on a fake client with the given interceptors.
func refusedWriteFixture(t *testing.T, funcs interceptor.Funcs) (client.Client, *VRouterBindingReconciler, *vrouterv1.VRouterBinding) {
	t.Helper()
	binding := ownedBinding([]string{"t0", "t1"}, &vrouterv1.RolloutSpec{
		Mode:         vrouterv1.RolloutModeFixedInterval,
		WaitInterval: metav1.Duration{Duration: time.Minute},
	})
	scheme := runtime.NewScheme()
	if err := vrouterv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(rolloutTemplate("cfg"), rolloutTarget("t0"), rolloutTarget("t1"), binding).
		WithStatusSubresource(&vrouterv1.VRouterBinding{}, &vrouterv1.VRouterConfig{}).
		WithInterceptorFuncs(funcs).
		Build()
	return cl, &VRouterBindingReconciler{Client: cl, Scheme: scheme}, binding
}

// assertStoredFrontier fails unless the stored frontier is t0 at stamp.
func assertStoredFrontier(t *testing.T, cl client.Client, binding *vrouterv1.VRouterBinding, stamp metav1.Time) *vrouterv1.VRouterBinding {
	t.Helper()
	var stored vrouterv1.VRouterBinding
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(binding), &stored); err != nil {
		t.Fatal(err)
	}
	if f := stored.Status.Rollout; f == nil || f.LastUpdatedTarget != "t0" || !f.LastUpdateTime.Equal(&stamp) {
		t.Errorf("stored frontier = %+v, want t0 at %v", f, stamp)
	}
	return &stored
}

// Mode FixedInterval: a config that another object creates between the
// walk's read and its write is not written, Ready reports it, and the
// frontier stays at the previous target instead of the stamp of the refused
// target.
func TestBindingWrite_FixedInterval_RefusedWriteAfterStampKeepsFrontier(t *testing.T) {
	inWay := configOf("b.t1", "t1", nil, handMadeSpec("t1"))
	cl, r, binding := refusedWriteFixture(t, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object,
			opts ...client.SubResourceUpdateOption) error {
			if err := c.SubResource(sub).Update(ctx, obj, opts...); err != nil {
				return err
			}
			b, ok := obj.(*vrouterv1.VRouterBinding)
			if ok && b.Status.Rollout != nil && b.Status.Rollout.LastUpdatedTarget == "t1" {
				// The stamp of t1 went out: another writer creates b.t1 now.
				if err := c.Create(ctx, inWay.DeepCopy()); err != nil && !apierrors.IsAlreadyExists(err) {
					return err
				}
			}
			return nil
		},
	})

	if _, err := r.onChange(t.Context(), reconcile.Request{}, binding); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	assertControlledByBinding(t, cl, "b.t0")
	backdateFrontier(t, cl, binding, 2*time.Minute)
	stampT0 := binding.Status.Rollout.LastUpdateTime

	res, err := r.onChange(t.Context(), reconcile.Request{}, binding)
	assertNoRequeue(t, res, err)
	stored := assertStoredFrontier(t, cl, binding, stampT0)
	assertNotControlledReady(t, stored, "b.t1", refusedCases()[0].message)
	cfg, ok := configIn(t, cl, "default", "b.t1")
	if !ok || cfg.Spec.Config != "hand-made" || metav1.GetControllerOf(cfg) != nil {
		t.Errorf("config b.t1 = %+v, want the hand-made config unchanged", cfg)
	}
}

// Mode FixedInterval: the create of a config that the cache had not seen
// fails with AlreadyExists. It is the same refusal: the frontier stays at the
// previous target, Ready reports it, and the next reconcile, with the config
// in the cache, names its cause.
func TestBindingWrite_FixedInterval_AlreadyExistsOnCreateKeepsFrontier(t *testing.T) {
	inWay := configOf("b.t1", "t1", nil, handMadeSpec("t1"))
	cl, r, binding := refusedWriteFixture(t, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetName() == "b.t1" {
				if err := c.Create(ctx, inWay.DeepCopy()); err != nil {
					return err
				}
				return apierrors.NewAlreadyExists(schema.GroupResource{Group: vrouterv1.GroupVersion.Group, Resource: "vrouterconfigs"}, "b.t1")
			}
			return c.Create(ctx, obj, opts...)
		},
	})

	if _, err := r.onChange(t.Context(), reconcile.Request{}, binding); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	backdateFrontier(t, cl, binding, 2*time.Minute)
	stampT0 := binding.Status.Rollout.LastUpdateTime

	res, err := r.onChange(t.Context(), reconcile.Request{}, binding)
	assertNoRequeue(t, res, err)
	stored := assertStoredFrontier(t, cl, binding, stampT0)
	assertNotControlledReady(t, stored, "b.t1", []string{"created by another writer"})

	res, err = r.onChange(t.Context(), reconcile.Request{}, stored)
	assertNoRequeue(t, res, err)
	assertStoredFrontier(t, cl, binding, stampT0)
	assertNotControlledReady(t, stored, "b.t1", refusedCases()[0].message)
}

// Mode FixedInterval: a stamp left on a refused target (the status update
// that restores the previous frontier failed) is harmless. The walk stamped
// t1 only after the wait of t0 had passed, so t1 may be written at once when
// the config in the way is gone, and that write stamps t1 again, so the wait
// after it is measured from the write.
func TestBindingRollout_StampLeftOnRefusedTargetIsHarmless(t *testing.T) {
	binding := ownedBinding([]string{"t0", "t1"}, &vrouterv1.RolloutSpec{
		Mode:         vrouterv1.RolloutModeFixedInterval,
		WaitInterval: metav1.Duration{Duration: time.Minute},
	})
	binding.Status.Rollout = &vrouterv1.RolloutStatus{
		LastUpdatedTarget: "t1", LastUpdateTime: metav1.NewTime(time.Now().Add(-time.Hour)),
	}
	cl, scheme := newRolloutFixture(t, rolloutTemplate("cfg"), rolloutTarget("t0"), rolloutTarget("t1"), binding)
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
	createObject(t, cl, configOf("b.t0", "t0", bindingOwner("b", ownedBindingUID), desiredSpec(t, r, binding, "t0")))
	createObject(t, cl, configOf("b.t1", "t1", nil, handMadeSpec("t1")))

	res, err := r.onChange(t.Context(), reconcile.Request{}, binding)
	assertNoRequeue(t, res, err)
	assertNotControlledReady(t, binding, "b.t1", refusedCases()[0].message)

	inWay, _ := configIn(t, cl, "default", "b.t1")
	if err := cl.Delete(t.Context(), inWay); err != nil {
		t.Fatal(err)
	}
	before := time.Now().Add(-time.Second)
	res, err = r.onChange(t.Context(), reconcile.Request{}, binding)
	if err != nil {
		t.Fatalf("reconcile after the delete: %v", err)
	}
	assertControlledByBinding(t, cl, "b.t1")
	if f := binding.Status.Rollout; f == nil || f.LastUpdatedTarget != "t1" || f.LastUpdateTime.Time.Before(before) {
		t.Errorf("frontier = %+v, want t1 stamped at the write", f)
	}
	if res.RequeueAfter != time.Minute {
		t.Errorf("result = %+v, want the full waitInterval after the write", res)
	}
}

// A config that no binding controls maps to the binding that generates a
// config of its name, so that its delete event queues that binding.
func TestBindingsForConfig_MapsGeneratedName(t *testing.T) {
	binding := ownedBinding([]string{"t0"}, nil)
	other := ownedBinding([]string{"t0"}, nil)
	other.Name, other.UID = "other", "uid-other"
	cl, scheme := newRolloutFixture(t, binding, other)
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
	handMade := configOf("b.t0", "t0", nil, handMadeSpec("elsewhere"))

	if reqs := r.bindingsOnSameTarget(t.Context(), handMade); len(reqs) != 0 {
		t.Fatalf("bindingsOnSameTarget = %v, want none: the config has no owner", reqs)
	}
	want := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "b"}}
	if reqs := r.bindingsForConfig(t.Context(), handMade); len(reqs) != 1 || reqs[0] != want {
		t.Fatalf("bindingsForConfig = %v, want [%v]", reqs, want)
	}
	if reqs := r.bindingsForConfig(t.Context(), inNamespace(handMade, "elsewhere")); len(reqs) != 0 {
		t.Fatalf("a config of another namespace queues %v, want none", reqs)
	}
}
