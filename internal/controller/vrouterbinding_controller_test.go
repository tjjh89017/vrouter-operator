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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

var _ = Describe("VRouterBinding Controller", func() {
	Context("When reconciling a resource", func() {
		const resourceName = "test-resource"

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}
		vrouterbinding := &vrouterv1.VRouterBinding{}

		BeforeEach(func() {
			By("creating the custom resource for the Kind VRouterBinding")
			err := k8sClient.Get(ctx, typeNamespacedName, vrouterbinding)
			if err != nil && errors.IsNotFound(err) {
				resource := &vrouterv1.VRouterBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name:      resourceName,
						Namespace: "default",
					},
					Spec: vrouterv1.VRouterBindingSpec{
						TemplateRefs: []vrouterv1.NameRef{{Name: "test-template"}},
						TargetRefs:   []vrouterv1.NameRef{{Name: "test-target"}},
					},
				}
				Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			}
		})

		AfterEach(func() {
			resource := &vrouterv1.VRouterBinding{}
			err := k8sClient.Get(ctx, typeNamespacedName, resource)
			Expect(err).NotTo(HaveOccurred())

			By("Cleanup the specific resource instance VRouterBinding")
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
		})
		It("should successfully reconcile the resource", func() {
			By("Reconciling the created resource")
			controllerReconciler := &VRouterBindingReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("effectiveTemplateRefs", func() {
		It("should return only templateRefs when templateRef is nil", func() {
			binding := &vrouterv1.VRouterBinding{
				Spec: vrouterv1.VRouterBindingSpec{
					TemplateRefs: []vrouterv1.NameRef{
						{Name: "tmpl-a"},
						{Name: "tmpl-b"},
					},
				},
			}
			refs := effectiveTemplateRefs(binding)
			Expect(refs).To(HaveLen(2))
			Expect(refs[0].Name).To(Equal("tmpl-a"))
			Expect(refs[1].Name).To(Equal("tmpl-b"))
		})

		It("should prepend templateRef when set", func() {
			binding := &vrouterv1.VRouterBinding{
				Spec: vrouterv1.VRouterBindingSpec{
					TemplateRef: &vrouterv1.NameRef{Name: "tmpl-priority"}, //nolint:staticcheck // deliberately exercises deprecated TemplateRef
					TemplateRefs: []vrouterv1.NameRef{
						{Name: "tmpl-a"},
						{Name: "tmpl-b"},
					},
				},
			}
			refs := effectiveTemplateRefs(binding)
			Expect(refs).To(HaveLen(3))
			Expect(refs[0].Name).To(Equal("tmpl-priority"))
			Expect(refs[1].Name).To(Equal("tmpl-a"))
			Expect(refs[2].Name).To(Equal("tmpl-b"))
		})

		It("should return single-element list when only templateRef is set", func() {
			binding := &vrouterv1.VRouterBinding{
				Spec: vrouterv1.VRouterBindingSpec{
					TemplateRef: &vrouterv1.NameRef{Name: "tmpl-only"}, //nolint:staticcheck // deliberately exercises deprecated TemplateRef
				},
			}
			refs := effectiveTemplateRefs(binding)
			Expect(refs).To(HaveLen(1))
			Expect(refs[0].Name).To(Equal("tmpl-only"))
		})

		It("should return empty when neither is set", func() {
			binding := &vrouterv1.VRouterBinding{}
			refs := effectiveTemplateRefs(binding)
			Expect(refs).To(BeEmpty())
		})

		It("should preserve namespace from templateRef", func() {
			binding := &vrouterv1.VRouterBinding{
				Spec: vrouterv1.VRouterBindingSpec{
					TemplateRef:  &vrouterv1.NameRef{Namespace: "ns-a", Name: "tmpl-a"}, //nolint:staticcheck // deliberately exercises deprecated TemplateRef
					TemplateRefs: []vrouterv1.NameRef{{Namespace: "ns-b", Name: "tmpl-b"}},
				},
			}
			refs := effectiveTemplateRefs(binding)
			Expect(refs).To(HaveLen(2))
			Expect(refs[0].Namespace).To(Equal("ns-a"))
			Expect(refs[1].Namespace).To(Equal("ns-b"))
		})
	})

	Context("Save field propagation to generated VRouterConfig", func() {
		var target *vrouterv1.VRouterTarget

		BeforeEach(func() {
			target = &vrouterv1.VRouterTarget{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "save-test-target",
					Namespace: "default",
				},
				Spec: vrouterv1.VRouterTargetSpec{
					Provider: vrouterv1.ProviderConfig{
						Type:     vrouterv1.ProviderKubeVirt,
						KubeVirt: &vrouterv1.KubeVirtConfig{Name: "save-test-vm"},
					},
				},
			}
			Expect(k8sClient.Create(ctx, target)).To(Succeed())
		})

		AfterEach(func() {
			Expect(k8sClient.Delete(ctx, target)).To(Succeed())
		})

		// generatedConfigFor runs onChange directly and fetches the generated VRouterConfig.
		generatedConfigFor := func(binding *vrouterv1.VRouterBinding) *vrouterv1.VRouterConfig {
			reconciler := &VRouterBindingReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			_, err := reconciler.onChange(ctx, reconcile.Request{}, binding)
			Expect(err).NotTo(HaveOccurred())

			cfg := &vrouterv1.VRouterConfig{}
			cfgName := binding.Name + "." + target.Name
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cfgName, Namespace: "default"}, cfg)).To(Succeed())
			return cfg
		}

		It("should keep an explicit save:false on the generated VRouterConfig", func() {
			falseVal := false
			binding := &vrouterv1.VRouterBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "save-false-binding",
					Namespace: "default",
				},
				Spec: vrouterv1.VRouterBindingSpec{
					TargetRefs: []vrouterv1.NameRef{{Name: target.Name}},
					Save:       &falseVal,
				},
			}
			Expect(k8sClient.Create(ctx, binding)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, binding) }()

			cfg := generatedConfigFor(binding)
			Expect(cfg.Spec.Save).NotTo(BeNil())
			Expect(*cfg.Spec.Save).To(BeFalse())
		})

		// NOTE: this test creates the binding and generated VRouterConfig
		// through the real envtest apiserver via generatedConfigFor, so the
		// fetched cfg.Spec.Save has already been round-tripped through
		// Create/Get. That round-trip means the apiserver's own
		// +kubebuilder:default=true marker fills in Save on the wire whether
		// or not the controller itself ever touched the field, so a
		// controller regression that forced Save to &true instead of
		// propagating binding.Spec.Save unchanged would be indistinguishable
		// from correct behavior here. This test therefore only pins CRD-level
		// defaulting (*cfg.Spec.Save == true when unset), not the binding
		// controller's own nil-propagation code path (the plain assignment
		// `Save: binding.Spec.Save` in vrouterbinding_controller.go). See
		// TestOnChange_SaveUnset_PropagatesNilWithoutForcingDefault below for
		// a fake-client (no apiserver defaulting) test of that code path.
		It("should apply the CRD default (save:true) when the binding leaves save unset", func() {
			binding := &vrouterv1.VRouterBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "save-unset-binding",
					Namespace: "default",
				},
				Spec: vrouterv1.VRouterBindingSpec{
					TargetRefs: []vrouterv1.NameRef{{Name: target.Name}},
				},
			}
			Expect(binding.Spec.Save).To(BeNil())
			Expect(k8sClient.Create(ctx, binding)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, binding) }()

			cfg := generatedConfigFor(binding)
			Expect(cfg.Spec.Save).NotTo(BeNil())
			Expect(*cfg.Spec.Save).To(BeTrue())
		})
	})
})

// TestOnChange_SaveUnset_PropagatesNilWithoutForcingDefault is the
// unit-level counterpart to the "should apply the CRD default (save:true)"
// envtest spec above. It uses a fake client instead of the real envtest
// apiserver, so there is no CRD-level +kubebuilder:default=true defaulting
// to fill in Save on the wire -- whatever onChange builds is exactly what
// ends up on the fetched object. This isolates the binding controller's own
// propagation code (`Save: binding.Spec.Save` in
// vrouterbinding_controller.go) from apiserver defaulting: if that line were
// ever changed to force a value (e.g. `Save: ptr.To(true)`) instead of
// passing the binding's own *bool through unchanged, this test would still
// see a non-nil Save and fail, whereas the envtest spec above could not
// detect that regression.
func TestOnChange_SaveUnset_PropagatesNilWithoutForcingDefault(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := vrouterv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to register scheme: %v", err)
	}

	target := &vrouterv1.VRouterTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "save-test-target", Namespace: "default"},
		Spec: vrouterv1.VRouterTargetSpec{
			Provider: vrouterv1.ProviderConfig{
				Type:     vrouterv1.ProviderKubeVirt,
				KubeVirt: &vrouterv1.KubeVirtConfig{Name: "save-test-vm"},
			},
		},
	}
	tmpl := &vrouterv1.VRouterTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "tmpl1", Namespace: "default"},
	}
	binding := &vrouterv1.VRouterBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "save-unset-binding", Namespace: "default"},
		Spec: vrouterv1.VRouterBindingSpec{
			TemplateRefs: []vrouterv1.NameRef{{Name: "tmpl1"}},
			TargetRefs:   []vrouterv1.NameRef{{Name: target.Name}},
			// Save intentionally left nil.
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(target, tmpl, binding).
		WithStatusSubresource(&vrouterv1.VRouterBinding{}).
		Build()
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}

	if _, err := r.onChange(context.Background(), reconcile.Request{}, binding); err != nil {
		t.Fatalf("onChange returned error: %v", err)
	}

	var cfg vrouterv1.VRouterConfig
	cfgName := binding.Name + "." + target.Name
	if err := cl.Get(context.Background(), types.NamespacedName{Name: cfgName, Namespace: "default"}, &cfg); err != nil {
		t.Fatalf("get generated VRouterConfig: %v", err)
	}
	if cfg.Spec.Save != nil {
		t.Errorf("cfg.Spec.Save = %v, want nil (the controller must propagate binding.Spec.Save unchanged, not force a default)", *cfg.Spec.Save)
	}
}

// TestOnChange_ParamsRefsMergePriority exercises the full onChange path
// (paramsRef resolution + MergeParamsLayers + render) for issue #34: a
// binding with paramsRefs, its own Params, and a target with Params must
// render a VRouterConfig where target.Params wins over binding.Params, which
// in turn wins over the merged paramsRefs, while a key set only by a
// paramsRef survives the fold untouched.
func TestOnChange_ParamsRefsMergePriority(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := vrouterv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to register scheme: %v", err)
	}

	target := &vrouterv1.VRouterTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "params-priority-target", Namespace: "default"},
		Spec: vrouterv1.VRouterTargetSpec{
			Provider: vrouterv1.ProviderConfig{
				Type:     vrouterv1.ProviderKubeVirt,
				KubeVirt: &vrouterv1.KubeVirtConfig{Name: "params-priority-vm"},
			},
			Params: apiextensionsv1.JSON{Raw: []byte(`{"key": "from-target"}`)},
		},
	}
	tmpl := &vrouterv1.VRouterTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "params-priority-tmpl", Namespace: "default"},
		Spec: vrouterv1.VRouterTemplateSpec{
			Config: "key={{ .key }} onlyRef={{ .onlyRef }}",
		},
	}
	paramsRef := &vrouterv1.VRouterParams{
		ObjectMeta: metav1.ObjectMeta{Name: "params-priority-ref", Namespace: "default"},
		Spec: vrouterv1.VRouterParamsSpec{
			Params: apiextensionsv1.JSON{Raw: []byte(`{"key": "from-ref", "onlyRef": "r"}`)},
		},
	}
	binding := &vrouterv1.VRouterBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "params-priority-binding", Namespace: "default"},
		Spec: vrouterv1.VRouterBindingSpec{
			TemplateRefs: []vrouterv1.NameRef{{Name: tmpl.Name}},
			ParamsRefs:   []vrouterv1.NameRef{{Name: paramsRef.Name}},
			TargetRefs:   []vrouterv1.NameRef{{Name: target.Name}},
			Params:       apiextensionsv1.JSON{Raw: []byte(`{"key": "from-binding"}`)},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(target, tmpl, paramsRef, binding).
		WithStatusSubresource(&vrouterv1.VRouterBinding{}).
		Build()
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}

	if _, err := r.onChange(context.Background(), reconcile.Request{}, binding); err != nil {
		t.Fatalf("onChange returned error: %v", err)
	}

	var cfg vrouterv1.VRouterConfig
	cfgName := binding.Name + "." + target.Name
	if err := cl.Get(context.Background(), types.NamespacedName{Name: cfgName, Namespace: "default"}, &cfg); err != nil {
		t.Fatalf("get generated VRouterConfig: %v", err)
	}

	if !strings.Contains(cfg.Spec.Config, "key=from-target") {
		t.Errorf("cfg.Spec.Config = %q, want it to contain %q (target.Params must win over binding.Params and paramsRefs)", cfg.Spec.Config, "key=from-target")
	}
	if !strings.Contains(cfg.Spec.Config, "onlyRef=r") {
		t.Errorf("cfg.Spec.Config = %q, want it to contain %q (a key only set by a paramsRef must survive the fold)", cfg.Spec.Config, "onlyRef=r")
	}
}

// TestOnChange_ParamsRefsListOrder_LaterRefOverridesEarlier isolates the
// paramsRefs wiring in onChange (as opposed to MergeParamsLayers itself,
// which is already pinned directly in internal/template): with
// binding.Params and target.Params silent on the shared key, the later
// paramsRefs entry must win, proving onChange resolves and folds paramsRefs
// in list order rather than, say, reversing them.
func TestOnChange_ParamsRefsListOrder_LaterRefOverridesEarlier(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := vrouterv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to register scheme: %v", err)
	}

	target := &vrouterv1.VRouterTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "params-order-target", Namespace: "default"},
		Spec: vrouterv1.VRouterTargetSpec{
			Provider: vrouterv1.ProviderConfig{
				Type:     vrouterv1.ProviderKubeVirt,
				KubeVirt: &vrouterv1.KubeVirtConfig{Name: "params-order-vm"},
			},
		},
	}
	tmpl := &vrouterv1.VRouterTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "params-order-tmpl", Namespace: "default"},
		Spec: vrouterv1.VRouterTemplateSpec{
			Config: "key={{ .key }}",
		},
	}
	paramsRef1 := &vrouterv1.VRouterParams{
		ObjectMeta: metav1.ObjectMeta{Name: "params-order-ref-1", Namespace: "default"},
		Spec:       vrouterv1.VRouterParamsSpec{Params: apiextensionsv1.JSON{Raw: []byte(`{"key": "ref1"}`)}},
	}
	paramsRef2 := &vrouterv1.VRouterParams{
		ObjectMeta: metav1.ObjectMeta{Name: "params-order-ref-2", Namespace: "default"},
		Spec:       vrouterv1.VRouterParamsSpec{Params: apiextensionsv1.JSON{Raw: []byte(`{"key": "ref2"}`)}},
	}
	binding := &vrouterv1.VRouterBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "params-order-binding", Namespace: "default"},
		Spec: vrouterv1.VRouterBindingSpec{
			TemplateRefs: []vrouterv1.NameRef{{Name: tmpl.Name}},
			ParamsRefs:   []vrouterv1.NameRef{{Name: paramsRef1.Name}, {Name: paramsRef2.Name}},
			TargetRefs:   []vrouterv1.NameRef{{Name: target.Name}},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(target, tmpl, paramsRef1, paramsRef2, binding).
		WithStatusSubresource(&vrouterv1.VRouterBinding{}).
		Build()
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}

	if _, err := r.onChange(context.Background(), reconcile.Request{}, binding); err != nil {
		t.Fatalf("onChange returned error: %v", err)
	}

	var cfg vrouterv1.VRouterConfig
	cfgName := binding.Name + "." + target.Name
	if err := cl.Get(context.Background(), types.NamespacedName{Name: cfgName, Namespace: "default"}, &cfg); err != nil {
		t.Fatalf("get generated VRouterConfig: %v", err)
	}

	if !strings.Contains(cfg.Spec.Config, "key=ref2") {
		t.Errorf("cfg.Spec.Config = %q, want it to contain %q (later paramsRefs entry must override an earlier one)", cfg.Spec.Config, "key=ref2")
	}
}

// TestOnChange_MissingParamsRef_ReportedLikeMissingTemplate pins that a
// paramsRef pointing at a VRouterParams that does not exist is handled the
// same way as a missing template: the binding reports it as Ready=False,
// reason UnresolvedReference, and does not create the VRouterConfig, instead
// of silently skipping the missing params layer.
func TestOnChange_MissingParamsRef_ReportedLikeMissingTemplate(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := vrouterv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to register scheme: %v", err)
	}

	target := &vrouterv1.VRouterTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "params-missing-target", Namespace: "default"},
		Spec: vrouterv1.VRouterTargetSpec{
			Provider: vrouterv1.ProviderConfig{
				Type:     vrouterv1.ProviderKubeVirt,
				KubeVirt: &vrouterv1.KubeVirtConfig{Name: "params-missing-vm"},
			},
		},
	}
	tmpl := &vrouterv1.VRouterTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "params-missing-tmpl", Namespace: "default"},
	}
	binding := &vrouterv1.VRouterBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "params-missing-binding", Namespace: "default"},
		Spec: vrouterv1.VRouterBindingSpec{
			TemplateRefs: []vrouterv1.NameRef{{Name: tmpl.Name}},
			ParamsRefs:   []vrouterv1.NameRef{{Name: "does-not-exist"}},
			TargetRefs:   []vrouterv1.NameRef{{Name: target.Name}},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(target, tmpl, binding).
		WithStatusSubresource(&vrouterv1.VRouterBinding{}).
		Build()
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}

	if _, err := r.onChange(context.Background(), reconcile.Request{}, binding); err != nil {
		t.Fatalf("onChange returned %v, want nil: the create event of the VRouterParams queues the binding", err)
	}
	cond := readyCondition(binding)
	if cond == nil || cond.Reason != vrouterv1.ReasonUnresolvedReference ||
		!strings.Contains(cond.Message, `paramsRefs[0] names VRouterParams "does-not-exist"`) {
		t.Errorf("Ready = %+v, want reason %s naming the missing paramsRef", cond, vrouterv1.ReasonUnresolvedReference)
	}

	var cfg vrouterv1.VRouterConfig
	cfgName := binding.Name + "." + target.Name
	getErr := cl.Get(context.Background(), types.NamespacedName{Name: cfgName, Namespace: "default"}, &cfg)
	if !errors.IsNotFound(getErr) {
		t.Errorf("VRouterConfig %q should not have been created when a paramsRef is missing, got err=%v", cfgName, getErr)
	}
}

// TestBindingsForParams pins the mapping-function semantics required by
// issue #34: editing a shared VRouterParams must re-render every binding
// that references it via spec.paramsRefs. It mirrors the (currently
// untested) bindingsForTemplate/bindingsForTarget full-list-and-filter
// pattern: a matching binding (same name, resolved namespace) is enqueued,
// a binding referencing a different name or the same name in a different
// namespace is not, and multiple matching bindings are all enqueued.
func TestBindingsForParams(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := vrouterv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to register scheme: %v", err)
	}

	params := &vrouterv1.VRouterParams{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-params", Namespace: "ns-a"},
	}
	matching := &vrouterv1.VRouterBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "binding-matching", Namespace: "ns-a"},
		Spec: vrouterv1.VRouterBindingSpec{
			ParamsRefs: []vrouterv1.NameRef{{Name: "shared-params"}},
		},
	}
	matchingSecond := &vrouterv1.VRouterBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "binding-matching-2", Namespace: "ns-a"},
		Spec: vrouterv1.VRouterBindingSpec{
			ParamsRefs: []vrouterv1.NameRef{{Name: "shared-params"}},
		},
	}
	differentName := &vrouterv1.VRouterBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "binding-different-name", Namespace: "ns-a"},
		Spec: vrouterv1.VRouterBindingSpec{
			ParamsRefs: []vrouterv1.NameRef{{Name: "other-params"}},
		},
	}
	differentNamespace := &vrouterv1.VRouterBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "binding-different-ns", Namespace: "ns-b"},
		Spec: vrouterv1.VRouterBindingSpec{
			ParamsRefs: []vrouterv1.NameRef{{Name: "shared-params", Namespace: "ns-b"}},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(params, matching, matchingSecond, differentName, differentNamespace).
		Build()
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}

	reqs := r.bindingsForParams(context.Background(), params)

	got := make(map[types.NamespacedName]bool, len(reqs))
	for _, req := range reqs {
		got[req.NamespacedName] = true
	}

	want := []types.NamespacedName{
		{Name: "binding-matching", Namespace: "ns-a"},
		{Name: "binding-matching-2", Namespace: "ns-a"},
	}
	if len(got) != len(want) {
		t.Fatalf("bindingsForParams returned %d requests, want %d: got=%v", len(got), len(want), reqs)
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("bindingsForParams missing expected request %v, got=%v", w, reqs)
		}
	}
	if got[(types.NamespacedName{Name: "binding-different-name", Namespace: "ns-a"})] {
		t.Errorf("bindingsForParams enqueued binding-different-name, which references a different params name")
	}
	if got[(types.NamespacedName{Name: "binding-different-ns", Namespace: "ns-b"})] {
		t.Errorf("bindingsForParams enqueued binding-different-ns, whose paramsRef resolves to namespace ns-b, not the params object's own ns-a")
	}
}
