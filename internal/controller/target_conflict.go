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
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// Only one VRouterConfig is applied to a VRouterTarget. Each apply loads a
// full configuration, so two configs on one router would replace each other.
// The active config of a target is the first one in the order of
// ConfigAppliesBefore; every other config of that target is in conflict and is
// never dispatched.

// configTarget returns the VRouterTarget that cfg applies to.
func configTarget(cfg *vrouterv1.VRouterConfig) client.ObjectKey {
	return client.ObjectKey{
		Namespace: vrouterv1.ResolveNamespace(cfg.Spec.TargetRef, cfg.Namespace),
		Name:      cfg.Spec.TargetRef.Name,
	}
}

// activeConfigOtherThan returns the active config of cfg's target when it is
// not cfg, or nil when cfg is the active one. configs is any list of
// VRouterConfigs; cfg itself need not be in it. A config that is being
// deleted does not count, nor does a config that names a target of another
// namespace: the controller does not apply it.
func activeConfigOtherThan(cfg *vrouterv1.VRouterConfig, configs []vrouterv1.VRouterConfig) *vrouterv1.VRouterConfig {
	target := configTarget(cfg)
	var active *vrouterv1.VRouterConfig
	for i := range configs {
		c := &configs[i]
		if c.Namespace == cfg.Namespace && c.Name == cfg.Name {
			continue
		}
		if !c.DeletionTimestamp.IsZero() || crossNamespaceTargetRef(c) || configTarget(c) != target ||
			!vrouterv1.ConfigAppliesBefore(c, cfg) {
			continue
		}
		if active == nil || vrouterv1.ConfigAppliesBefore(c, active) {
			active = c
		}
	}
	return active
}

// listAllConfigs lists the VRouterConfigs of every namespace. A config can
// name a target in another namespace when the webhooks are off; the callers
// skip such a config, which the controller does not apply.
func listAllConfigs(ctx context.Context, reader client.Reader) ([]vrouterv1.VRouterConfig, error) {
	var list vrouterv1.VRouterConfigList
	if err := reader.List(ctx, &list); err != nil {
		return nil, fmt.Errorf("list VRouterConfigs: %w", err)
	}
	return list.Items, nil
}

// targetConflictMessage describes why cfg is not applied.
func targetConflictMessage(cfg, active *vrouterv1.VRouterConfig) string {
	return fmt.Sprintf("VRouterTarget %s is used by the older VRouterConfig %s/%s; "+
		"only one VRouterConfig per target is applied", configTarget(cfg), active.Namespace, active.Name)
}

// configsSharingTarget returns, from the cache, the VRouterConfigs that apply
// to the same target as obj, obj itself excluded.
func configsSharingTarget(ctx context.Context, reader client.Reader, obj client.Object) []vrouterv1.VRouterConfig {
	cfg, ok := obj.(*vrouterv1.VRouterConfig)
	if !ok {
		return nil
	}
	configs, err := listAllConfigs(ctx, reader)
	if err != nil {
		return nil
	}
	target := configTarget(cfg)
	var out []vrouterv1.VRouterConfig
	for i := range configs {
		c := &configs[i]
		if c.Namespace == cfg.Namespace && c.Name == cfg.Name {
			continue
		}
		if configTarget(c) == target {
			out = append(out, *c)
		}
	}
	return out
}

// targetUseChanged passes the VRouterConfig events that can change the active
// config of a target: a create, a delete, a change of spec.targetRef, and the
// start of a deletion. It also passes a change of the controller owner
// reference, which decides whether a binding may write the config, so that a
// binding blocked by a config starts at once when a user sets that reference.
// The binding writes the reference only when it creates or takes over a
// config, so its normal updates add no event. It drops status updates, which
// are most events.
var targetUseChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldCfg, okOld := e.ObjectOld.(*vrouterv1.VRouterConfig)
		newCfg, okNew := e.ObjectNew.(*vrouterv1.VRouterConfig)
		if !okOld || !okNew {
			return false
		}
		return configTarget(oldCfg) != configTarget(newCfg) ||
			oldCfg.DeletionTimestamp.IsZero() != newCfg.DeletionTimestamp.IsZero() ||
			!equality.Semantic.DeepEqual(metav1.GetControllerOf(oldCfg), metav1.GetControllerOf(newCfg))
	},
}
