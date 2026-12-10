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

	"k8s.io/apimachinery/pkg/api/meta"
	kubevirtv1 "kubevirt.io/api/core/v1"
)

// LocalKubeVirtServed reports whether the API server behind mapper serves the
// KubeVirt VirtualMachineInstance kind. Only a no-match answer means absent;
// any other error is returned so a transient API failure does not silently
// turn off the VMI watch.
func LocalKubeVirtServed(mapper meta.RESTMapper) (bool, error) {
	gvk := kubevirtv1.VirtualMachineInstanceGroupVersionKind
	_, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	switch {
	case err == nil:
		return true, nil
	case meta.IsNoMatchError(err):
		return false, nil
	default:
		return false, fmt.Errorf("check whether %s is served: %w", gvk, err)
	}
}
