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

const ProviderKubeVirt ProviderType = "kubevirt"

// KubeVirtConfig holds KubeVirt provider configuration and router identification.
type KubeVirtConfig struct {
	// Name of the VirtualMachine / VirtualMachineInstance.
	Name string `json:"name"`
	// Namespace the VirtualMachine / VirtualMachineInstance lives in. Defaults
	// to the VRouterTarget's own namespace when omitted. Without Kubeconfig
	// the VM runs in the operator's cluster, and a value set here must equal
	// the VRouterTarget's own namespace: the admission webhook rejects any
	// other namespace, and the controllers do not use such a target. With
	// Kubeconfig it names a namespace in the remote cluster and can be any
	// namespace there.
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// Kubeconfig selects a remote KubeVirt cluster that runs the VM. When
	// omitted, the VM runs in the cluster the operator runs in. When set,
	// the VMI lookup, the virt-launcher Pod lookup and the pod exec all go to
	// the cluster in the kubeconfig's current-context, and Namespace names a
	// namespace in that cluster.
	//
	// Experimental: this field and its behavior can change in a later release without a deprecation period.
	// +optional
	Kubeconfig *KubeconfigRef `json:"kubeconfig,omitempty"`
}

// KubeconfigRef references a kubeconfig stored in a Secret.
type KubeconfigRef struct {
	// SecretRef names the Secret and the data key that hold the kubeconfig
	// of a remote KubeVirt cluster, an experimental feature that can change
	// in a later release. The Secret must be in the VRouterTarget's own
	// namespace. Only the current-context is used, and it must carry inline
	// credentials: exec, auth-provider, tokenFile, client-certificate,
	// client-key and certificate-authority are rejected.
	SecretRef SecretKeyRef `json:"secretRef"`
}
