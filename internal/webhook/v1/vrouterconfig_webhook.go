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
var vrouterconfiglog = logf.Log.WithName("vrouterconfig-resource")

// SetupVRouterConfigWebhookWithManager registers the webhook for VRouterConfig in the manager.
func SetupVRouterConfigWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &vrouterv1.VRouterConfig{}).
		WithValidator(&VRouterConfigCustomValidator{Client: mgr.GetClient()}).
		WithDefaulter(&VRouterConfigCustomDefaulter{}).
		Complete()
}

// TODO(user): EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!

// +kubebuilder:webhook:path=/mutate-vrouter-kojuro-date-v1-vrouterconfig,mutating=true,failurePolicy=fail,sideEffects=None,groups=vrouter.kojuro.date,resources=vrouterconfigs,verbs=create;update,versions=v1,name=mvrouterconfig-v1.kb.io,admissionReviewVersions=v1

// VRouterConfigCustomDefaulter struct is responsible for setting default values on the custom resource of the
// Kind VRouterConfig when those are created or updated.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as it is used only for temporary operations and does not need to be deeply copied.
type VRouterConfigCustomDefaulter struct {
	// TODO(user): Add more fields as needed for defaulting
}

var _ admission.Defaulter[*vrouterv1.VRouterConfig] = &VRouterConfigCustomDefaulter{}

// Default implements admission.Defaulter so a webhook will be registered for the Kind VRouterConfig.
func (d *VRouterConfigCustomDefaulter) Default(_ context.Context, obj *vrouterv1.VRouterConfig) error {
	vrouterconfig := obj
	vrouterconfiglog.Info("Defaulting for VRouterConfig", "name", vrouterconfig.GetName())

	return nil
}

// TODO(user): change verbs to "verbs=create;update;delete" if you want to enable deletion validation.
// NOTE: The 'path' attribute must follow a specific pattern and should not be modified directly here.
// Modifying the path for an invalid path can cause API server errors; failing to locate the webhook.
// +kubebuilder:webhook:path=/validate-vrouter-kojuro-date-v1-vrouterconfig,mutating=false,failurePolicy=fail,sideEffects=None,groups=vrouter.kojuro.date,resources=vrouterconfigs,verbs=create;update,versions=v1,name=vvrouterconfig-v1.kb.io,admissionReviewVersions=v1

// VRouterConfigCustomValidator struct is responsible for validating the VRouterConfig resource
// when it is created, updated, or deleted.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as this struct is used only for temporary operations and does not need to be deeply copied.
type VRouterConfigCustomValidator struct {
	client.Client
}

var _ admission.Validator[*vrouterv1.VRouterConfig] = &VRouterConfigCustomValidator{}

// ValidateCreate implements admission.Validator so a webhook will be registered for the type VRouterConfig.
func (v *VRouterConfigCustomValidator) ValidateCreate(ctx context.Context, obj *vrouterv1.VRouterConfig) (admission.Warnings, error) {
	vrouterconfig := obj
	vrouterconfiglog.Info("Validation for VRouterConfig upon creation", "name", vrouterconfig.GetName())
	if err := validateVRouterConfig(ctx, v.Client, vrouterconfig); err != nil {
		return nil, err
	}
	return append(configSaveWarnings(ctx, v.Client, vrouterconfig), configTargetWarnings(ctx, v.Client, vrouterconfig)...), nil
}

// configSaveWarnings warns when cfg sets save: false for a vrouter-daemon target.
func configSaveWarnings(ctx context.Context, cl client.Client, cfg *vrouterv1.VRouterConfig) admission.Warnings {
	return saveFalseWarnings(ctx, cl, cfg.Spec.Save, []client.ObjectKey{configTargetKey(cfg)})
}

// ValidateUpdate implements admission.Validator so a webhook will be registered for the type VRouterConfig.
func (v *VRouterConfigCustomValidator) ValidateUpdate(ctx context.Context, oldObj, newObj *vrouterv1.VRouterConfig) (admission.Warnings, error) {
	vrouterconfig := newObj
	vrouterconfiglog.Info("Validation for VRouterConfig upon update", "name", vrouterconfig.GetName())

	// Skip targetRef validation while the object is being deleted. The targetRef
	// may already be gone, and rejecting updates (e.g. finalizer removal) here
	// would deadlock deletion of the VRouterConfig and its owning binding.
	if !vrouterconfig.GetDeletionTimestamp().IsZero() {
		return nil, nil
	}
	if err := validateVRouterConfig(ctx, v.Client, vrouterconfig); err != nil {
		return nil, err
	}
	var warnings admission.Warnings
	if saveWarningNeeded(oldObj.Spec.Save, newObj.Spec.Save,
		[]client.ObjectKey{configTargetKey(oldObj)}, []client.ObjectKey{configTargetKey(newObj)}) {
		warnings = configSaveWarnings(ctx, v.Client, vrouterconfig)
	}
	if configTargetKey(oldObj) == configTargetKey(newObj) {
		return warnings, nil
	}
	return append(warnings, configTargetWarnings(ctx, v.Client, vrouterconfig)...), nil
}

func validateVRouterConfig(ctx context.Context, cl client.Client, cfg *vrouterv1.VRouterConfig) error {
	ns := vrouterv1.ResolveNamespace(cfg.Spec.TargetRef, cfg.Namespace)
	if ns != cfg.Namespace {
		return fmt.Errorf("cross-namespace reference not allowed: spec.targetRef may only reference the same namespace")
	}
	var target vrouterv1.VRouterTarget
	if err := cl.Get(ctx, types.NamespacedName{Namespace: cfg.Namespace, Name: cfg.Spec.TargetRef.Name}, &target); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("spec.targetRef %q not found", cfg.Spec.TargetRef.Name)
		}
		return fmt.Errorf("get targetRef: %w", err)
	}
	return nil
}

// ValidateDelete implements admission.Validator so a webhook will be registered for the type VRouterConfig.
func (v *VRouterConfigCustomValidator) ValidateDelete(_ context.Context, obj *vrouterv1.VRouterConfig) (admission.Warnings, error) {
	vrouterconfig := obj
	vrouterconfiglog.Info("Validation for VRouterConfig upon deletion", "name", vrouterconfig.GetName())

	return nil, nil
}
