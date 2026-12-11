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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// listBindingConfigs returns the VRouterConfigs of every namespace.
func listBindingConfigs(t *testing.T, c client.Reader) []vrouterv1.VRouterConfig {
	t.Helper()
	var list vrouterv1.VRouterConfigList
	if err := c.List(t.Context(), &list); err != nil {
		t.Fatal(err)
	}
	return list.Items
}

// With the webhooks off, a binding can name a reference in another
// namespace. The controller refuses it: the generated config would carry the
// target name only, so a config rendered for other/r1 would apply to
// default/r1. The binding reports the reference and writes nothing.
func TestBinding_RefusesReferenceInAnotherNamespace(t *testing.T) {
	cases := []struct {
		name  string
		field string
		kind  string
		edit  func(b *vrouterv1.VRouterBinding)
	}{
		{"target", "targetRefs[0]", "VRouterTarget", func(b *vrouterv1.VRouterBinding) {
			b.Spec.TargetRefs = []vrouterv1.NameRef{{Name: "r1", Namespace: "other"}}
		}},
		{"template", "templateRefs[0]", "VRouterTemplate", func(b *vrouterv1.VRouterBinding) {
			b.Spec.TemplateRefs = []vrouterv1.NameRef{{Name: "tmpl", Namespace: "other"}}
		}},
		{"deprecated template", "templateRef", "VRouterTemplate", func(b *vrouterv1.VRouterBinding) {
			b.Spec.TemplateRef = &vrouterv1.NameRef{Name: "tmpl", Namespace: "other"} //nolint:staticcheck // the deprecated field stays supported
		}},
		{"params", "paramsRefs[0]", "VRouterParams", func(b *vrouterv1.VRouterBinding) {
			b.Spec.ParamsRefs = []vrouterv1.NameRef{{Name: "p", Namespace: "other"}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			otherTarget := rolloutTarget("r1")
			otherTarget.Namespace = "other"
			otherTmpl := rolloutTemplate("other")
			otherTmpl.Namespace = "other"
			otherParams := &vrouterv1.VRouterParams{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "other"}}
			b := rolloutBinding([]string{"r1"}, nil)
			b.Finalizers = []string{vrouterv1.FinalizerName}
			tc.edit(b)
			cl, scheme := newRolloutFixture(t, rolloutTemplate("x"), rolloutTarget("r1"),
				otherTarget, otherTmpl, otherParams, b)
			r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}

			res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: bindingKey})
			if err != nil {
				t.Fatalf("Reconcile returned %v, want nil: a change of the binding queues it again", err)
			}
			if res.RequeueAfter != 0 {
				t.Errorf("RequeueAfter = %v, want none", res.RequeueAfter)
			}
			if cfgs := listBindingConfigs(t, cl); len(cfgs) != 0 {
				t.Fatalf("%d VRouterConfigs written, want none", len(cfgs))
			}
			c := readyCondition(readBinding(t, cl))
			if c == nil || c.Status != metav1.ConditionFalse || c.Reason != vrouterv1.ReasonUnresolvedReference {
				t.Fatalf("Ready = %+v, want False/%s", c, vrouterv1.ReasonUnresolvedReference)
			}
			for _, want := range []string{tc.field, tc.kind, `namespace "other"`, `"default"`} {
				if !strings.Contains(c.Message, want) {
					t.Errorf("Ready message %q does not contain %q", c.Message, want)
				}
			}
		})
	}
}

// A binding that already wrote its configs and then gets a reference to
// another namespace keeps every config as it is: none is changed or deleted
// as an orphan.
func TestBinding_CrossNamespaceReferenceKeepsExistingConfigs(t *testing.T) {
	otherTarget := rolloutTarget("r2")
	otherTarget.Namespace = "other"
	b := rolloutBinding([]string{"r1"}, nil)
	b.Finalizers = []string{vrouterv1.FinalizerName}
	cl, scheme := newRolloutFixture(t, rolloutTemplate("x"), rolloutTarget("r1"), otherTarget, b)
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
	req := ctrl.Request{NamespacedName: bindingKey}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	before, ok := getConfig(t, cl, "r1")
	if !ok {
		t.Fatal("the valid binding did not write b.r1")
	}

	// r1 leaves targetRefs, so b.r1 would be an orphan.
	edited := readBinding(t, cl)
	edited.Spec.TargetRefs = []vrouterv1.NameRef{{Name: "r2", Namespace: "other"}}
	if err := cl.Update(t.Context(), edited); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}

	after, ok := getConfig(t, cl, "r1")
	if !ok {
		t.Fatal("b.r1 was deleted while the binding has a reference to another namespace")
	}
	if after.ResourceVersion != before.ResourceVersion {
		t.Errorf("b.r1 was changed: resourceVersion %s -> %s", before.ResourceVersion, after.ResourceVersion)
	}
	if cfgs := listBindingConfigs(t, cl); len(cfgs) != 1 {
		t.Errorf("%d VRouterConfigs, want only b.r1", len(cfgs))
	}
	if c := readyCondition(readBinding(t, cl)); c == nil || c.Reason != vrouterv1.ReasonUnresolvedReference {
		t.Errorf("Ready = %+v, want reason %s", c, vrouterv1.ReasonUnresolvedReference)
	}
}

// A reference whose namespace field names the binding's own namespace is
// the same as an empty one.
func TestBinding_ExplicitOwnNamespaceIsAccepted(t *testing.T) {
	b := rolloutBinding(nil, nil)
	b.Spec.TargetRefs = []vrouterv1.NameRef{{Name: "r1", Namespace: "default"}}
	b.Finalizers = []string{vrouterv1.FinalizerName}
	cl, scheme := newRolloutFixture(t, rolloutTemplate("x"), rolloutTarget("r1"), b)
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: bindingKey}); err != nil {
		t.Fatal(err)
	}
	if _, ok := getConfig(t, cl, "r1"); !ok {
		t.Fatal("b.r1 not written")
	}
	if c := readyCondition(readBinding(t, cl)); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Ready = %+v, want True", c)
	}
}

// A binding keeps all of its targets on one render: with one referenced
// object missing it writes no config, changes none and deletes no orphan.
// It reports the missing object and returns no error, so no backoff loop
// runs; the create event of the object queues the binding again.
func TestBinding_MissingReferenceWritesNothingAndNamesTheObject(t *testing.T) {
	cases := []struct {
		name    string
		edit    func(b *vrouterv1.VRouterBinding)
		message string
	}{
		{"target", func(b *vrouterv1.VRouterBinding) {
			b.Spec.TargetRefs = append(b.Spec.TargetRefs, vrouterv1.NameRef{Name: "gone"})
		}, `targetRefs[2] names VRouterTarget "gone", which does not exist in namespace "default"`},
		{"template", func(b *vrouterv1.VRouterBinding) {
			b.Spec.TemplateRefs = append(b.Spec.TemplateRefs, vrouterv1.NameRef{Name: "gone"})
		}, `templateRefs[1] names VRouterTemplate "gone", which does not exist in namespace "default"`},
		{"params", func(b *vrouterv1.VRouterBinding) {
			b.Spec.ParamsRefs = []vrouterv1.NameRef{{Name: "gone"}}
		}, `paramsRefs[0] names VRouterParams "gone", which does not exist in namespace "default"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api, r := writeFixture(t, []string{"t0", "t1", "t2"}, nil)
			req := ctrl.Request{NamespacedName: bindingKey}
			if _, err := r.Reconcile(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			before := map[string]string{}
			for _, cfg := range listBindingConfigs(t, api) {
				before[cfg.Name] = cfg.ResourceVersion
			}

			// A new render for every target, t2 leaves targetRefs (b.t2 would
			// be an orphan), and one reference is missing.
			var tmpl vrouterv1.VRouterTemplate
			if err := api.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "tmpl"}, &tmpl); err != nil {
				t.Fatal(err)
			}
			tmpl.Spec.Config = "cfg2"
			if err := api.Update(t.Context(), &tmpl); err != nil {
				t.Fatal(err)
			}
			b := readBinding(t, api)
			b.Spec.TargetRefs = []vrouterv1.NameRef{{Name: "t0"}, {Name: "t1"}}
			tc.edit(b)
			if err := api.Update(t.Context(), b); err != nil {
				t.Fatal(err)
			}

			res, err := r.Reconcile(t.Context(), req)
			if err != nil {
				t.Fatalf("Reconcile returned %v, want nil", err)
			}
			if res.RequeueAfter != 0 {
				t.Errorf("RequeueAfter = %v, want none", res.RequeueAfter)
			}
			after := listBindingConfigs(t, api)
			if len(after) != len(before) {
				t.Errorf("%d VRouterConfigs, want the %d from before", len(after), len(before))
			}
			for _, cfg := range after {
				if before[cfg.Name] != cfg.ResourceVersion {
					t.Errorf("%s changed while a reference is missing", cfg.Name)
				}
			}
			c := readyCondition(readBinding(t, api))
			if c == nil || c.Status != metav1.ConditionFalse || c.Reason != vrouterv1.ReasonUnresolvedReference ||
				c.Message != tc.message {
				t.Fatalf("Ready = %+v, want False/%s with message %q", c, vrouterv1.ReasonUnresolvedReference, tc.message)
			}
		})
	}
}

// The watches queue a binding when an object that it names and that was
// missing is created.
func TestBinding_WatchesMapTheCreatedObjectToTheBinding(t *testing.T) {
	b := rolloutBinding([]string{"t0"}, nil)
	b.Spec.ParamsRefs = []vrouterv1.NameRef{{Name: "p"}}
	cl, scheme := newRolloutFixture(t, b)
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
	params := &vrouterv1.VRouterParams{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"}}
	for name, reqs := range map[string][]ctrl.Request{
		"target":   r.bindingsForTarget(t.Context(), rolloutTarget("t0")),
		"template": r.bindingsForTemplate(t.Context(), rolloutTemplate("x")),
		"params":   r.bindingsForParams(t.Context(), params),
	} {
		if len(reqs) != 1 || reqs[0].NamespacedName != bindingKey {
			t.Errorf("%s: requests = %v, want the binding", name, reqs)
		}
	}
}

// After the missing object is created, the next reconcile writes every
// target and Ready is True again.
func TestBinding_MissingTargetCreatedLaterCompletes(t *testing.T) {
	b := rolloutBinding([]string{"t0", "t1"}, nil)
	b.Finalizers = []string{vrouterv1.FinalizerName}
	cl, scheme := newRolloutFixture(t, rolloutTemplate("x"), rolloutTarget("t0"), b)
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}
	req := ctrl.Request{NamespacedName: bindingKey}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if cfgs := listBindingConfigs(t, cl); len(cfgs) != 0 {
		t.Fatalf("%d VRouterConfigs written while t1 is missing, want none", len(cfgs))
	}
	if err := cl.Create(t.Context(), rolloutTarget("t1")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if cfgs := listBindingConfigs(t, cl); len(cfgs) != 2 {
		t.Fatalf("%d VRouterConfigs, want 2", len(cfgs))
	}
	if c := readyCondition(readBinding(t, cl)); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("Ready = %+v, want True", c)
	}
}
