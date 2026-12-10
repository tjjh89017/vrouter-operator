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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// The controller applies only the oldest VRouterConfig of a VRouterTarget.
// These admission warnings point out a second user of a target early. They
// never reject an object: the webhook can be off, it reads a cache that can
// lag, and only the controller decides which config is applied.

const targetInUseWarning = "VRouterTarget %s is already used by %s; only the oldest VRouterConfig of a target is applied, " +
	"so the VRouterConfig for this target will not be applied while that one exists"

// configTargetKey returns the VRouterTarget that cfg applies to.
func configTargetKey(cfg *vrouterv1.VRouterConfig) client.ObjectKey {
	return client.ObjectKey{
		Namespace: vrouterv1.ResolveNamespace(cfg.Spec.TargetRef, cfg.Namespace),
		Name:      cfg.Spec.TargetRef.Name,
	}
}

// configTargetWarnings warns when another VRouterConfig that is not being
// deleted already uses the target of cfg. A failed lookup gives no warning.
func configTargetWarnings(ctx context.Context, cl client.Client, cfg *vrouterv1.VRouterConfig) admission.Warnings {
	var configs vrouterv1.VRouterConfigList
	if err := cl.List(ctx, &configs); err != nil {
		return nil
	}
	target := configTargetKey(cfg)
	for i := range configs.Items {
		other := &configs.Items[i]
		if other.Namespace == cfg.Namespace && other.Name == cfg.Name {
			continue
		}
		if other.DeletionTimestamp.IsZero() && configTargetKey(other) == target {
			return admission.Warnings{fmt.Sprintf(targetInUseWarning, target,
				fmt.Sprintf("VRouterConfig %s/%s", other.Namespace, other.Name))}
		}
	}
	return nil
}

// bindingTargetWarnings warns, once per target of binding, when another
// VRouterBinding of the namespace lists the same target, or a VRouterConfig
// that this binding does not own uses it. A failed lookup gives no warning.
func bindingTargetWarnings(ctx context.Context, cl client.Client, binding *vrouterv1.VRouterBinding) admission.Warnings {
	var bindings vrouterv1.VRouterBindingList
	if err := cl.List(ctx, &bindings, client.InNamespace(binding.Namespace)); err != nil {
		return nil
	}
	var configs vrouterv1.VRouterConfigList
	if err := cl.List(ctx, &configs); err != nil {
		return nil
	}
	var warnings admission.Warnings
	for _, ref := range binding.Spec.TargetRefs {
		target := client.ObjectKey{Namespace: vrouterv1.ResolveNamespace(ref, binding.Namespace), Name: ref.Name}
		if user := otherTargetUser(binding, target, bindings.Items, configs.Items); user != "" {
			warnings = append(warnings, fmt.Sprintf(targetInUseWarning, target, user))
		}
	}
	return warnings
}

// otherTargetUser names a binding other than binding that lists target, or a
// config not owned by binding that uses it, or returns "".
func otherTargetUser(binding *vrouterv1.VRouterBinding, target client.ObjectKey,
	bindings []vrouterv1.VRouterBinding, configs []vrouterv1.VRouterConfig) string {
	for i := range bindings {
		other := &bindings[i]
		if other.Name == binding.Name || !other.DeletionTimestamp.IsZero() {
			continue
		}
		for _, ref := range other.Spec.TargetRefs {
			if ref.Name == target.Name && vrouterv1.ResolveNamespace(ref, other.Namespace) == target.Namespace {
				return fmt.Sprintf("VRouterBinding %s/%s", other.Namespace, other.Name)
			}
		}
	}
	for i := range configs {
		cfg := &configs[i]
		if !cfg.DeletionTimestamp.IsZero() || configTargetKey(cfg) != target {
			continue
		}
		if owner := metav1.GetControllerOf(cfg); owner != nil && owner.Kind == "VRouterBinding" &&
			owner.Name == binding.Name && cfg.Namespace == binding.Namespace {
			continue
		}
		return fmt.Sprintf("VRouterConfig %s/%s", cfg.Namespace, cfg.Name)
	}
	return ""
}
