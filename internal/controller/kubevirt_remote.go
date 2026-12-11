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

	"sigs.k8s.io/controller-runtime/pkg/client"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// isRemoteKubeVirt reports whether the target's VM runs in a remote KubeVirt
// cluster. The local VMI watches do not see such a VM.
func isRemoteKubeVirt(target *vrouterv1.VRouterTarget) bool {
	kv := target.Spec.Provider.KubeVirt
	return kv != nil && kv.Kubeconfig != nil
}

// isLocalKubeVirt reports whether the target's VM runs in the operator's
// own cluster, where a VMI watch sees its start and stop.
func isLocalKubeVirt(target *vrouterv1.VRouterTarget) bool {
	kv := target.Spec.Provider.KubeVirt
	return target.Spec.Provider.Type != vrouterv1.ProviderProxmox &&
		target.Spec.Provider.Type != vrouterv1.ProviderVRouterDaemon && kv != nil && kv.Kubeconfig == nil
}

// localKubeVirtVMIMatches reports whether a local VMI event with the given
// name and namespace concerns the target. Remote targets never match.
func localKubeVirtVMIMatches(target *vrouterv1.VRouterTarget, vmiName, vmiNS string) bool {
	kv := target.Spec.Provider.KubeVirt
	if kv == nil || kv.Kubeconfig != nil {
		return false
	}
	ns := kv.Namespace
	if ns == "" {
		ns = target.Namespace
	}
	return kv.Name == vmiName && ns == vmiNS
}

// targetsForKubeconfigSecret lists the VRouterTargets in the Secret's
// namespace whose provider.kubevirt.kubeconfig references that Secret.
func targetsForKubeconfigSecret(ctx context.Context, reader client.Reader, secret client.Object) []vrouterv1.VRouterTarget {
	var list vrouterv1.VRouterTargetList
	if err := reader.List(ctx, &list, client.InNamespace(secret.GetNamespace())); err != nil {
		return nil
	}
	var out []vrouterv1.VRouterTarget
	for i := range list.Items {
		t := &list.Items[i]
		if isRemoteKubeVirt(t) && t.Spec.Provider.KubeVirt.Kubeconfig.SecretRef.Name == secret.GetName() {
			out = append(out, *t)
		}
	}
	return out
}
