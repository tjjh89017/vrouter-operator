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

package v1

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// nolint:unused
// log is for logging in this package.
var vrouterbindinglog = logf.Log.WithName("vrouterbinding-resource")

// SetupVRouterBindingWebhookWithManager registers the webhook for VRouterBinding in the manager.
func SetupVRouterBindingWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &vrouterv1.VRouterBinding{}).
		WithValidator(&VRouterBindingCustomValidator{Client: mgr.GetClient()}).
		WithDefaulter(&VRouterBindingCustomDefaulter{}).
		Complete()
}

// +kubebuilder:webhook:path=/mutate-vrouter-kojuro-date-v1-vrouterbinding,mutating=true,failurePolicy=fail,sideEffects=None,groups=vrouter.kojuro.date,resources=vrouterbindings,verbs=create;update,versions=v1,name=mvrouterbinding-v1.kb.io,admissionReviewVersions=v1

// VRouterBindingCustomDefaulter struct is responsible for setting default values on the custom resource of the
// Kind VRouterBinding when those are created or updated.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as it is used only for temporary operations and does not need to be deeply copied.
type VRouterBindingCustomDefaulter struct{}

var _ admission.Defaulter[*vrouterv1.VRouterBinding] = &VRouterBindingCustomDefaulter{}

// Default implements admission.Defaulter so a webhook will be registered for the Kind VRouterBinding.
func (d *VRouterBindingCustomDefaulter) Default(_ context.Context, obj *vrouterv1.VRouterBinding) error {
	vrouterbinding := obj
	vrouterbindinglog.Info("Defaulting for VRouterBinding", "name", vrouterbinding.GetName())
	return nil
}

// TODO(user): change verbs to "verbs=create;update;delete" if you want to enable deletion validation.
// NOTE: The 'path' attribute must follow a specific pattern and should not be modified directly here.
// Modifying the path for an invalid path can cause API server errors; failing to locate the webhook.
// +kubebuilder:webhook:path=/validate-vrouter-kojuro-date-v1-vrouterbinding,mutating=false,failurePolicy=fail,sideEffects=None,groups=vrouter.kojuro.date,resources=vrouterbindings,verbs=create;update,versions=v1,name=vvrouterbinding-v1.kb.io,admissionReviewVersions=v1

// VRouterBindingCustomValidator struct is responsible for validating the VRouterBinding resource
// when it is created, updated, or deleted.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as this struct is used only for temporary operations and does not need to be deeply copied.
type VRouterBindingCustomValidator struct {
	client.Client
}

var _ admission.Validator[*vrouterv1.VRouterBinding] = &VRouterBindingCustomValidator{}

// ValidateCreate implements admission.Validator so a webhook will be registered for the type VRouterBinding.
func (v *VRouterBindingCustomValidator) ValidateCreate(ctx context.Context, obj *vrouterv1.VRouterBinding) (admission.Warnings, error) {
	vrouterbinding := obj
	vrouterbindinglog.Info("Validation for VRouterBinding upon creation", "name", vrouterbinding.GetName())
	warnings := deprecationWarnings(vrouterbinding)
	if err := checkLabelValueName("metadata.name", vrouterbinding.Name); err != nil {
		return warnings, err
	}
	if err := checkTargetNames(bindingTargets(vrouterbinding)); err != nil {
		return warnings, err
	}
	if err := validateBinding(ctx, v.Client, vrouterbinding); err != nil {
		return warnings, err
	}
	warnings = append(warnings, saveFalseWarnings(ctx, v.Client, vrouterbinding.Spec.Save, bindingTargets(vrouterbinding))...)
	return append(warnings, bindingTargetWarnings(ctx, v.Client, vrouterbinding, bindingTargets(vrouterbinding))...), nil
}

// ValidateUpdate implements admission.Validator so a webhook will be registered for the type VRouterBinding.
func (v *VRouterBindingCustomValidator) ValidateUpdate(ctx context.Context, oldObj, newObj *vrouterv1.VRouterBinding) (admission.Warnings, error) {
	vrouterbinding := newObj
	vrouterbindinglog.Info("Validation for VRouterBinding upon update", "name", vrouterbinding.GetName())
	warnings := deprecationWarnings(vrouterbinding)

	// Skip ref existence validation while the object is being deleted. Referenced
	// targets/templates may already be gone, and rejecting updates (e.g. finalizer
	// removal) here would deadlock deletion of the binding.
	if !vrouterbinding.GetDeletionTimestamp().IsZero() {
		return warnings, nil
	}
	// The name cannot change on update. Only a target that the update adds
	// is checked, so an update is not rejected for a name it did not add.
	added := addedTargets(oldObj, vrouterbinding)
	if err := checkTargetNames(added); err != nil {
		return warnings, err
	}
	if err := validateBinding(ctx, v.Client, vrouterbinding); err != nil {
		return warnings, err
	}
	if saveWarningNeeded(oldObj.Spec.Save, vrouterbinding.Spec.Save, bindingTargets(oldObj), bindingTargets(vrouterbinding)) {
		warnings = append(warnings, saveFalseWarnings(ctx, v.Client, vrouterbinding.Spec.Save, bindingTargets(vrouterbinding))...)
	}
	return append(warnings, bindingTargetWarnings(ctx, v.Client, vrouterbinding, added)...), nil
}

// ValidateDelete implements admission.Validator so a webhook will be registered for the type VRouterBinding.
func (v *VRouterBindingCustomValidator) ValidateDelete(_ context.Context, obj *vrouterv1.VRouterBinding) (admission.Warnings, error) {
	vrouterbinding := obj
	vrouterbindinglog.Info("Validation for VRouterBinding upon deletion", "name", vrouterbinding.GetName())
	return nil, nil
}

// checkTargetNames rejects a target name that cannot be a label value.
func checkTargetNames(targets []client.ObjectKey) error {
	for _, key := range targets {
		if err := checkLabelValueName("spec.targetRefs name", key.Name); err != nil {
			return err
		}
	}
	return nil
}

// deprecationWarnings returns admission warnings for deprecated fields.
func deprecationWarnings(binding *vrouterv1.VRouterBinding) admission.Warnings {
	var warnings admission.Warnings
	if binding.Spec.TemplateRef != nil { //nolint:staticcheck // backward compat
		warnings = append(warnings, "spec.templateRef is deprecated, use spec.templateRefs instead")
	}
	return warnings
}

func validateBinding(ctx context.Context, cl client.Client, binding *vrouterv1.VRouterBinding) error {
	if len(binding.Spec.TargetRefs) == 0 {
		return fmt.Errorf("spec.targetRefs must not be empty")
	}

	// Verify at least one template ref is provided.
	if binding.Spec.TemplateRef == nil && len(binding.Spec.TemplateRefs) == 0 { //nolint:staticcheck // backward compat
		return fmt.Errorf("at least one of spec.templateRef or spec.templateRefs must be set")
	}

	// Verify templateRef exists (if set).
	if binding.Spec.TemplateRef != nil { //nolint:staticcheck // backward compat
		var tmpl vrouterv1.VRouterTemplate
		ref := *binding.Spec.TemplateRef //nolint:staticcheck // backward compat
		ns := vrouterv1.ResolveNamespace(ref, binding.Namespace)
		if ns != binding.Namespace {
			return fmt.Errorf("cross-namespace reference not allowed: spec.templateRef may only reference the same namespace")
		}
		if err := cl.Get(ctx, types.NamespacedName{Namespace: ns, Name: ref.Name}, &tmpl); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("spec.templateRef %q (namespace %q) not found", ref.Name, ns)
			}
			return fmt.Errorf("get templateRef: %w", err)
		}
	}

	// Verify each templateRefs entry exists.
	for i, ref := range binding.Spec.TemplateRefs {
		var tmpl vrouterv1.VRouterTemplate
		ns := vrouterv1.ResolveNamespace(ref, binding.Namespace)
		if ns != binding.Namespace {
			return fmt.Errorf("cross-namespace reference not allowed: spec.templateRefs[%d] may only reference the same namespace", i)
		}
		if err := cl.Get(ctx, types.NamespacedName{Namespace: ns, Name: ref.Name}, &tmpl); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("spec.templateRefs[%d] %q (namespace %q) not found", i, ref.Name, ns)
			}
			return fmt.Errorf("get templateRefs[%d] %q: %w", i, ref.Name, err)
		}
	}

	// Verify each paramsRefs entry exists. paramsRefs is optional: an empty
	// list is valid and simply skips this loop.
	for i, ref := range binding.Spec.ParamsRefs {
		var params vrouterv1.VRouterParams
		ns := vrouterv1.ResolveNamespace(ref, binding.Namespace)
		if ns != binding.Namespace {
			return fmt.Errorf("cross-namespace reference not allowed: spec.paramsRefs[%d] may only reference the same namespace", i)
		}
		if err := cl.Get(ctx, types.NamespacedName{Namespace: ns, Name: ref.Name}, &params); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("spec.paramsRefs[%d] %q (namespace %q) not found", i, ref.Name, ns)
			}
			return fmt.Errorf("get paramsRefs[%d] %q: %w", i, ref.Name, err)
		}
	}

	// Verify each targetRef exists.
	for i, ref := range binding.Spec.TargetRefs {
		var target vrouterv1.VRouterTarget
		ns := vrouterv1.ResolveNamespace(ref, binding.Namespace)
		if ns != binding.Namespace {
			return fmt.Errorf("cross-namespace reference not allowed: spec.targetRefs[%d] may only reference the same namespace", i)
		}
		if err := cl.Get(ctx, types.NamespacedName{Namespace: ns, Name: ref.Name}, &target); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("spec.targetRefs %q (namespace %q) not found", ref.Name, ns)
			}
			return fmt.Errorf("get targetRef %q: %w", ref.Name, err)
		}
	}

	if err := validateRollout(binding.Spec.Rollout); err != nil {
		return err
	}

	return nil
}
