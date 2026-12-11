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
	"strings"
	"testing"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// kubevirtTarget builds a KubeVirt VRouterTarget in testNamespace for VM
// "vm1" in vmNamespace. remote adds a kubeconfig Secret reference.
func kubevirtTarget(vmNamespace string, remote bool) *vrouterv1.VRouterTarget {
	kv := &vrouterv1.KubeVirtConfig{Name: "vm1", Namespace: vmNamespace}
	if remote {
		kv.Kubeconfig = &vrouterv1.KubeconfigRef{
			SecretRef: vrouterv1.SecretKeyRef{Name: "remote", Key: "kubeconfig"},
		}
	}
	return &vrouterv1.VRouterTarget{
		ObjectMeta: metaObj("r1"),
		Spec: vrouterv1.VRouterTargetSpec{
			Provider: vrouterv1.ProviderConfig{Type: vrouterv1.ProviderKubeVirt, KubeVirt: kv},
		},
	}
}

func TestVRouterTargetValidate_KubeVirtNamespace(t *testing.T) {
	tests := []struct {
		name        string
		vmNamespace string
		remote      bool
		wantErr     bool
	}{
		{name: "in-cluster, other namespace", vmNamespace: otherNamespace, wantErr: true},
		{name: "in-cluster, own namespace", vmNamespace: testNamespace},
		{name: "in-cluster, empty namespace", vmNamespace: ""},
		{name: "remote, other namespace", vmNamespace: otherNamespace, remote: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := &VRouterTargetCustomValidator{}
			target := kubevirtTarget(tt.vmNamespace, tt.remote)

			_, createErr := v.ValidateCreate(context.Background(), target)
			// The update starts from a valid target, so only the new
			// namespace can make it fail.
			_, updateErr := v.ValidateUpdate(context.Background(), kubevirtTarget("", false), target)

			for op, err := range map[string]error{"create": createErr, "update": updateErr} {
				if !tt.wantErr {
					if err != nil {
						t.Fatalf("%s: expected no error, got %v", op, err)
					}
					continue
				}
				if err == nil {
					t.Fatalf("%s: expected an error, got nil", op)
				}
				if !strings.Contains(err.Error(), "provider.kubevirt.namespace") {
					t.Fatalf("%s: error = %q, want it to name provider.kubevirt.namespace", op, err.Error())
				}
			}
		})
	}
}
