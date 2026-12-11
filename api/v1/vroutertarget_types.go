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
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// VRouterTargetSpec defines the desired state of VRouterTarget.
type VRouterTargetSpec struct {
	Provider ProviderConfig `json:"provider"`
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	// +optional
	Params apiextensionsv1.JSON `json:"params,omitempty"`
}

// VRouterTargetStatus defines the observed state of VRouterTarget.
type VRouterTargetStatus struct {
	// ProxmoxNode is the Proxmox cluster node currently hosting the VM.
	// Populated and kept up-to-date by the ProxmoxCluster controller.
	// +optional
	ProxmoxNode string `json:"proxmoxNode,omitempty"`
	// LastRebootTime is the start of the latest guest boot that was detected
	// as a reboot, on the operator clock. The ProxmoxCluster controller sets
	// it when the VM uptime is within 1.5× syncInterval. For a VM in a remote
	// KubeVirt cluster (experimental), the VRouterTarget controller sets it
	// when BootID changes. The VRouterConfig controller uses it to force one
	// re-apply after a reboot.
	// +optional
	LastRebootTime *metav1.Time `json:"lastRebootTime,omitempty"`
	// BootID is the boot ID of the guest kernel that the VRouterTarget
	// controller read at its last successful poll. It is set only for a VM
	// in a remote KubeVirt cluster (kubevirt.kubeconfig), which is an
	// experimental feature: the field can change in a later release. A
	// changed value marks a new boot of the guest and sets LastRebootTime.
	// A KubeVirt VM in the operator's own cluster does not use it, because
	// a VMI watch covers that path.
	// +optional
	BootID string `json:"bootID,omitempty"`
	// VMRunning reflects whether the target VM was observed as running during
	// the most recent poll by the VRouterTarget controller.
	// +optional
	VMRunning bool `json:"vmRunning,omitempty"`
	// Conditions report why the controllers do not use this VRouterTarget.
	// Ready=False with reason UnresolvedReference: provider.proxmox.clusterRef
	// names a ProxmoxCluster of another namespace, or the target is refused
	// as invalid, for example a KubeVirt target without kubeconfig whose
	// kubevirt.namespace names another namespace. The VRouterTarget
	// controller does not poll such a target, and its VRouterConfigs are not
	// applied. The condition is removed when the spec is fixed; a target that
	// is used has no Ready condition.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName={vrt,vroutertarget}
// +kubebuilder:printcolumn:name="VM Running",type=boolean,JSONPath=`.status.vmRunning`

// VRouterTarget is the Schema for the vroutertargets API.
type VRouterTarget struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   VRouterTargetSpec   `json:"spec,omitempty"`
	Status VRouterTargetStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// VRouterTargetList contains a list of VRouterTarget.
type VRouterTargetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VRouterTarget `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &VRouterTarget{}, &VRouterTargetList{})
		return nil
	})
}
