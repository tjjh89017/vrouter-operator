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

// configTargetKey returns the VRouterTarget that cfg applies to.
func configTargetKey(cfg *vrouterv1.VRouterConfig) client.ObjectKey {
	return client.ObjectKey{
		Namespace: vrouterv1.ResolveNamespace(cfg.Spec.TargetRef, cfg.Namespace),
		Name:      cfg.Spec.TargetRef.Name,
	}
}

// configTargetWarnings warns when another VRouterConfig that is not being
// deleted uses the target of cfg, and says which of the two is applied, by
// the order of the controller. A failed lookup gives no warning.
func configTargetWarnings(ctx context.Context, cl client.Client, cfg *vrouterv1.VRouterConfig) admission.Warnings {
	var configs vrouterv1.VRouterConfigList
	if err := cl.List(ctx, &configs); err != nil {
		return nil
	}
	self := cfg.DeepCopy()
	if self.CreationTimestamp.IsZero() {
		self.CreationTimestamp = metav1.Now()
	}
	target := configTargetKey(cfg)
	var first *vrouterv1.VRouterConfig
	for i := range configs.Items {
		other := &configs.Items[i]
		if other.Namespace == cfg.Namespace && other.Name == cfg.Name {
			continue
		}
		if !other.DeletionTimestamp.IsZero() || configTargetKey(other) != target {
			continue
		}
		if first == nil || vrouterv1.ConfigAppliesBefore(other, first) {
			first = other
		}
	}
	if first == nil {
		return nil
	}
	other := fmt.Sprintf("%s/%s", first.Namespace, first.Name)
	if vrouterv1.ConfigAppliesBefore(first, self) {
		return admission.Warnings{fmt.Sprintf("VRouterTarget %s is already used by the older VRouterConfig %s; "+
			"only the oldest VRouterConfig of a target is applied, so this VRouterConfig will not be applied while %s exists",
			target, other, other)}
	}
	return admission.Warnings{fmt.Sprintf("VRouterTarget %s is also used by VRouterConfig %s; "+
		"only the oldest VRouterConfig of a target is applied, so this older VRouterConfig will be applied and %s "+
		"will not be applied while this one exists", target, other, other)}
}

// bindingTargetWarnings warns for each target in targets that another
// VRouterBinding of the namespace lists, or that a VRouterConfig not owned by
// binding uses. A failed lookup gives no warning.
func bindingTargetWarnings(ctx context.Context, cl client.Client, binding *vrouterv1.VRouterBinding,
	targets []client.ObjectKey) admission.Warnings {
	if len(targets) == 0 {
		return nil
	}
	var bindings vrouterv1.VRouterBindingList
	if err := cl.List(ctx, &bindings, client.InNamespace(binding.Namespace)); err != nil {
		return nil
	}
	var configs vrouterv1.VRouterConfigList
	if err := cl.List(ctx, &configs); err != nil {
		return nil
	}
	var warnings admission.Warnings
	for _, target := range targets {
		if cfg := otherConfigOnTarget(binding, target, configs.Items); cfg != "" {
			// The config of this binding for target is created after cfg,
			// so cfg is the older one and stays applied.
			warnings = append(warnings, fmt.Sprintf("VRouterTarget %s is already used by the older VRouterConfig %s; "+
				"only the oldest VRouterConfig of a target is applied, so the VRouterConfig of this binding for it "+
				"will not be applied while %s exists", target, cfg, cfg))
			continue
		}
		if other := otherBindingOnTarget(binding, target, bindings.Items); other != "" {
			warnings = append(warnings, fmt.Sprintf("VRouterTarget %s is also listed by VRouterBinding %s; "+
				"only the oldest VRouterConfig of a target is applied, so the VRouterConfig of only one of the two "+
				"bindings for it will be applied", target, other))
		}
	}
	return warnings
}

// bindingTargets returns the targets of binding, in order.
func bindingTargets(binding *vrouterv1.VRouterBinding) []client.ObjectKey {
	keys := make([]client.ObjectKey, 0, len(binding.Spec.TargetRefs))
	for _, ref := range binding.Spec.TargetRefs {
		keys = append(keys, client.ObjectKey{Namespace: vrouterv1.ResolveNamespace(ref, binding.Namespace), Name: ref.Name})
	}
	return keys
}

// addedTargets returns the targets of newBinding that oldBinding does not
// list, so that an update warns only about an overlap it adds.
func addedTargets(oldBinding, newBinding *vrouterv1.VRouterBinding) []client.ObjectKey {
	had := map[client.ObjectKey]bool{}
	for _, key := range bindingTargets(oldBinding) {
		had[key] = true
	}
	var added []client.ObjectKey
	for _, key := range bindingTargets(newBinding) {
		if !had[key] {
			added = append(added, key)
		}
	}
	return added
}

// otherBindingOnTarget names a binding other than binding that lists target,
// or returns "".
func otherBindingOnTarget(binding *vrouterv1.VRouterBinding, target client.ObjectKey, bindings []vrouterv1.VRouterBinding) string {
	for i := range bindings {
		other := &bindings[i]
		if other.Name == binding.Name || !other.DeletionTimestamp.IsZero() {
			continue
		}
		for _, key := range bindingTargets(other) {
			if key == target {
				return fmt.Sprintf("%s/%s", other.Namespace, other.Name)
			}
		}
	}
	return ""
}

// otherConfigOnTarget names a VRouterConfig not owned by binding that uses
// target, or returns "".
func otherConfigOnTarget(binding *vrouterv1.VRouterBinding, target client.ObjectKey, configs []vrouterv1.VRouterConfig) string {
	for i := range configs {
		cfg := &configs[i]
		if !cfg.DeletionTimestamp.IsZero() || configTargetKey(cfg) != target {
			continue
		}
		if owner := metav1.GetControllerOf(cfg); owner != nil && owner.Kind == "VRouterBinding" &&
			owner.Name == binding.Name && cfg.Namespace == binding.Namespace {
			continue
		}
		return fmt.Sprintf("%s/%s", cfg.Namespace, cfg.Name)
	}
	return ""
}
