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
