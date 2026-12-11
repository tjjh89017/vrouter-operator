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
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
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

// ownershipCase is a VRouterConfig that binding "b" does not control.
type ownershipCase struct {
	name   string
	owners []metav1.OwnerReference
	// cause is a part of the Ready message that tells this case apart.
	cause string
}

func ownershipCases() []ownershipCase {
	return []ownershipCase{
		{
			name:  "a no controller owner reference",
			cause: "it has no controller owner reference",
		},
		{
			name: "b controlled by another object",
			owners: []metav1.OwnerReference{{
				APIVersion: "v1", Kind: "ConfigMap", Name: "keeper", UID: "uid-keeper", Controller: new(true),
			}},
			cause: `it is controlled by ConfigMap "keeper"`,
		},
		{
			name: "c earlier binding of the same name",
			owners: []metav1.OwnerReference{{
				APIVersion: vrouterv1.GroupVersion.String(), Kind: "VRouterBinding", Name: "b",
				UID: "uid-b-earlier", Controller: new(true), BlockOwnerDeletion: new(true),
			}},
			cause: "the garbage collector deletes it",
		},
		{
			// Binding "b.t0" with target "x" and binding "b" with target
			// "t0.x" both generate "b.t0.x", so another binding can control
			// a config with a name that binding "b" generates.
			name: "b controlled by another binding with a colliding generated name",
			owners: []metav1.OwnerReference{{
				APIVersion: vrouterv1.GroupVersion.String(), Kind: "VRouterBinding", Name: "b.t0",
				UID: "uid-b-t0", Controller: new(true), BlockOwnerDeletion: new(true),
			}},
			cause: `it is controlled by VRouterBinding "b.t0"`,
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

func assertNotControlledReady(t *testing.T, binding *vrouterv1.VRouterBinding, cfgName, cause string) {
	t.Helper()
	cond := readyCondition(binding)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != vrouterv1.ReasonConfigNotControlled {
		t.Fatalf("Ready = %+v, want False/%s", cond, vrouterv1.ReasonConfigNotControlled)
	}
	for _, part := range []string{`"` + cfgName + `"`, cause, "Delete it", vrouterv1.LabelBinding} {
		if !strings.Contains(cond.Message, part) {
			t.Errorf("Ready message = %q, want it to contain %q", cond.Message, part)
		}
	}
}

func assertControlledByBinding(t *testing.T, cl client.Client, name string) {
	t.Helper()
	cfg, ok := configIn(t, cl, "default", name)
	if !ok {
		t.Fatalf("config %s was not written", name)
	}
	if owner := metav1.GetControllerOf(cfg); owner == nil || owner.UID != ownedBindingUID {
		t.Fatalf("config %s controller = %+v, want UID %s", name, owner, ownedBindingUID)
	}
}

// The orphan cleanup deletes only the configs that the binding controls, by
// UID; a config with the binding label and a name that is not desired stays.
func TestBindingOrphanCleanup_KeepsConfigsNotControlled(t *testing.T) {
	for _, tc := range ownershipCases() {
		t.Run(tc.name, func(t *testing.T) {
			binding := ownedBinding([]string{"t0"}, nil)
			ownOrphan := configOf("b.dropped", "dropped", []metav1.OwnerReference{{
				APIVersion: vrouterv1.GroupVersion.String(), Kind: "VRouterBinding", Name: "b",
				UID: ownedBindingUID, Controller: new(true),
			}}, handMadeSpec("dropped"))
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

// Mode Disabled: the binding writes nothing to a config with a desired name
// that it does not control, still writes its other configs, and reports the
// config in Ready without a requeue and without an error.
func TestBindingWrite_Disabled_SkipsConfigNotControlled(t *testing.T) {
	for _, tc := range ownershipCases() {
		t.Run(tc.name, func(t *testing.T) {
			binding := ownedBinding([]string{"t0", "t1"}, nil)
			foreign := configOf("b.t0", "t0", tc.owners, handMadeSpec("t0"))
			cl, scheme := newRolloutFixture(t, rolloutTemplate("cfg"), rolloutTarget("t0"), rolloutTarget("t1"), binding, foreign)
			r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
			before, _ := configIn(t, cl, "default", "b.t0")

			res, err := r.onChange(t.Context(), reconcile.Request{}, binding)
			if err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if res != (ctrl.Result{}) {
				t.Errorf("result = %+v, want no requeue", res)
			}
			assertUnchanged(t, cl, before)
			assertControlledByBinding(t, cl, "b.t1")
			assertNotControlledReady(t, binding, "b.t0", tc.cause)

			// A second reconcile with nothing new writes nothing: no loop.
			rv := binding.ResourceVersion
			res, err = r.onChange(t.Context(), reconcile.Request{}, binding)
			if err != nil || res != (ctrl.Result{}) {
				t.Fatalf("second reconcile = %+v, %v; want no requeue and no error", res, err)
			}
			if binding.ResourceVersion != rv {
				t.Errorf("second reconcile wrote the binding: resourceVersion %q, want %q", binding.ResourceVersion, rv)
			}
			assertUnchanged(t, cl, before)
		})
	}
}

// Mode FixedInterval: the walk stops before a config that the binding does
// not control, even when its spec already matches the render, and does not
// move its frontier past it.
func TestBindingWrite_FixedInterval_StopsAtConfigNotControlled(t *testing.T) {
	rollout := &vrouterv1.RolloutSpec{
		Mode:         vrouterv1.RolloutModeFixedInterval,
		WaitInterval: metav1.Duration{Duration: time.Minute},
	}
	for _, tc := range ownershipCases() {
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

				for range 2 {
					backdateFrontier(t, cl, binding, 2*time.Minute)
					res, err := r.onChange(t.Context(), reconcile.Request{}, binding)
					if err != nil {
						t.Fatalf("reconcile at b.t1: %v", err)
					}
					if res != (ctrl.Result{}) {
						t.Errorf("result = %+v, want no requeue", res)
					}
					if f := binding.Status.Rollout; f == nil || f.LastUpdatedTarget != "t0" {
						t.Errorf("frontier = %+v, want t0", f)
					}
					if _, ok := getConfig(t, cl, "t2"); ok {
						t.Error("config b.t2 was written past the config that the binding does not control")
					}
					assertUnchanged(t, cl, before)
					assertNotControlledReady(t, binding, "b.t1", tc.cause)
				}
			})
		}
	}
}

// Mode WaitForApplied: a Failed config that the binding does not control does
// not halt the rollout as a Failed config of the binding would; the walk
// reports it as not controlled.
func TestBindingWrite_WaitForApplied_FailedConfigNotControlledIsNoHalt(t *testing.T) {
	tc := ownershipCases()[2]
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
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if res != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue", res)
	}
	assertUnchanged(t, cl, before)
	assertNotControlledReady(t, binding, "b.t0", tc.cause)
}

// Mode WaitForApplied: the write gate does not take the Applied condition of
// a frontier config that the binding does not control as the Applied of its
// own write.
func TestBindingRollout_GateIgnoresAppliedOfConfigNotControlled(t *testing.T) {
	binding := ownedBinding([]string{"t0", "t1"}, &vrouterv1.RolloutSpec{
		Mode:         vrouterv1.RolloutModeWaitForApplied,
		PollInterval: metav1.Duration{Duration: 10 * time.Second},
	})
	binding.Status.Rollout = &vrouterv1.RolloutStatus{
		LastUpdatedTarget: "t1",
		LastUpdateTime:    metav1.NewTime(time.Now().Add(-time.Hour)),
	}
	cl, scheme := newRolloutFixture(t, rolloutTemplate("cfg"), rolloutTarget("t0"), rolloutTarget("t1"), binding)
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
	createObject(t, cl, configOf("b.t1", "t1", nil, desiredSpec(t, r, binding, "t1")))
	markConfigApplied(t, cl, "t1", time.Now().Add(-time.Hour))

	res, err := r.onChange(t.Context(), reconcile.Request{}, binding)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if res.RequeueAfter != 10*time.Second {
		t.Errorf("result = %+v, want a poll after 10s", res)
	}
	if _, ok := getConfig(t, cl, "t0"); ok {
		t.Error("config b.t0 was written on the Applied condition of a config that the binding does not control")
	}
}

// Case c ends by itself: the event of the earlier binding's config maps to
// the binding of the same name, and once the garbage collector deleted that
// config the next reconcile writes the binding's own config.
func TestBindingWrite_EarlierBindingConfigReplacedAfterGarbageCollection(t *testing.T) {
	for _, mode := range []*vrouterv1.RolloutSpec{nil, {Mode: vrouterv1.RolloutModeWaitForApplied}} {
		t.Run(mode.EffectiveMode(), func(t *testing.T) {
			tc := ownershipCases()[2]
			binding := ownedBinding([]string{"t0"}, mode)
			earlier := configOf("b.t0", "t0", tc.owners, handMadeSpec("t0"))
			cl, scheme := newRolloutFixture(t, rolloutTemplate("cfg"), rolloutTarget("t0"), binding, earlier)
			r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}

			if _, err := r.onChange(t.Context(), reconcile.Request{}, binding); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			assertNotControlledReady(t, binding, "b.t0", tc.cause)

			gone, _ := configIn(t, cl, "default", "b.t0")
			if err := cl.Delete(t.Context(), gone); err != nil {
				t.Fatalf("delete as the garbage collector does: %v", err)
			}
			want := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "b"}}
			if reqs := r.bindingsForConfig(t.Context(), gone); len(reqs) != 1 || reqs[0] != want {
				t.Fatalf("the delete event of b.t0 queues %v, want [%v]", reqs, want)
			}

			if _, err := r.onChange(t.Context(), reconcile.Request{}, binding); err != nil {
				t.Fatalf("reconcile after the delete: %v", err)
			}
			assertControlledByBinding(t, cl, "b.t0")
			if cond := readyCondition(binding); cond != nil && cond.Reason == vrouterv1.ReasonConfigNotControlled {
				t.Errorf("Ready = %+v after the config was written", cond)
			}
		})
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

// Mode FixedInterval: a config that another object creates between the
// walk's read and its write is not written, Ready reports it, and the
// frontier stays at the previous target instead of the stamp of the refused
// target.
func TestBindingWrite_FixedInterval_RefusedWriteAfterStampKeepsFrontier(t *testing.T) {
	binding := ownedBinding([]string{"t0", "t1"}, &vrouterv1.RolloutSpec{
		Mode:         vrouterv1.RolloutModeFixedInterval,
		WaitInterval: metav1.Duration{Duration: time.Minute},
	})
	scheme := runtime.NewScheme()
	if err := vrouterv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	inWay := configOf("b.t1", "t1", nil, handMadeSpec("t1"))
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(rolloutTemplate("cfg"), rolloutTarget("t0"), rolloutTarget("t1"), binding).
		WithStatusSubresource(&vrouterv1.VRouterBinding{}, &vrouterv1.VRouterConfig{}).
		WithInterceptorFuncs(interceptor.Funcs{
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
		}).
		Build()
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}

	if _, err := r.onChange(t.Context(), reconcile.Request{}, binding); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	assertControlledByBinding(t, cl, "b.t0")
	backdateFrontier(t, cl, binding, 2*time.Minute)
	stampT0 := binding.Status.Rollout.LastUpdateTime

	res, err := r.onChange(t.Context(), reconcile.Request{}, binding)
	if err != nil {
		t.Fatalf("reconcile at b.t1: %v", err)
	}
	if res != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue", res)
	}
	var stored vrouterv1.VRouterBinding
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(binding), &stored); err != nil {
		t.Fatal(err)
	}
	if f := stored.Status.Rollout; f == nil || f.LastUpdatedTarget != "t0" || !f.LastUpdateTime.Equal(&stampT0) {
		t.Errorf("stored frontier = %+v, want t0 at %v", f, stampT0)
	}
	assertNotControlledReady(t, &stored, "b.t1", "it has no controller owner reference")
	cfg, ok := configIn(t, cl, "default", "b.t1")
	if !ok || cfg.Spec.Config != "hand-made" || metav1.GetControllerOf(cfg) != nil {
		t.Errorf("config b.t1 = %+v, want the hand-made config unchanged", cfg)
	}
}
