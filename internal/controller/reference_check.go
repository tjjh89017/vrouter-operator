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
	"fmt"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// The checks below cover two references: VRouterConfig.spec.targetRef and
// VRouterTarget.spec.provider.proxmox.clusterRef. Each may only name an
// object of the referencing object's own namespace: a VRouterTarget of
// another namespace reaches a router that this namespace may not use, a
// ProxmoxCluster of another namespace holds credentials that it may not use,
// and the guest agent runs the apply script as root. The validating webhook
// rejects such a reference, but it can be off, and it does not check again
// an object that was admitted before the rule existed. So the controllers
// refuse these two references too.

// crossNamespaceTargetRef reports whether cfg names a VRouterTarget of
// another namespace.
func crossNamespaceTargetRef(cfg *vrouterv1.VRouterConfig) bool {
	return configTarget(cfg).Namespace != cfg.Namespace
}

// targetRefRefusal returns why cfg is not applied because of its targetRef,
// or "" when the reference can be used.
func targetRefRefusal(cfg *vrouterv1.VRouterConfig) string {
	if !crossNamespaceTargetRef(cfg) {
		return ""
	}
	return fmt.Sprintf("spec.targetRef names VRouterTarget %s in another namespace; "+
		"a VRouterConfig may only use a VRouterTarget of its own namespace %q", configTarget(cfg), cfg.Namespace)
}

// clusterRefRefusal returns why target is not used because of
// provider.proxmox.clusterRef, or "" when the reference can be used. Only a
// Proxmox target reads the reference, so only its type is checked.
func clusterRefRefusal(target *vrouterv1.VRouterTarget) string {
	px := target.Spec.Provider.Proxmox
	if target.Spec.Provider.Type != vrouterv1.ProviderProxmox || px == nil {
		return ""
	}
	ns := vrouterv1.ResolveNamespace(px.ClusterRef, target.Namespace)
	if ns == target.Namespace {
		return ""
	}
	return fmt.Sprintf("provider.proxmox.clusterRef names ProxmoxCluster %s/%s in another namespace; "+
		"a VRouterTarget may only use a ProxmoxCluster of its own namespace %q", ns, px.ClusterRef.Name, target.Namespace)
}
