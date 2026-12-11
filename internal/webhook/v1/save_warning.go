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
	"slices"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// saveFalseWarnings warns for each target in targets whose provider type is
// vrouter-daemon when save is false: the vrouter-daemon agent always saves
// the applied configuration, so save: false has no effect there. It is a
// warning and not a rejection, because the configuration is still applied.
// A target that cannot be read gives no warning; the existence check of the
// webhook reports a missing target.
func saveFalseWarnings(ctx context.Context, cl client.Client, save *bool, targets []client.ObjectKey) admission.Warnings {
	if save == nil || *save {
		return nil
	}
	var warnings admission.Warnings
	for _, key := range targets {
		var target vrouterv1.VRouterTarget
		if err := cl.Get(ctx, key, &target); err != nil {
			continue
		}
		if target.Spec.Provider.Type == vrouterv1.ProviderVRouterDaemon {
			warnings = append(warnings, fmt.Sprintf("spec.save: false has no effect for VRouterTarget %s: "+
				"its provider type is vrouter-daemon, and the vrouter-daemon agent always saves the configuration", key))
		}
	}
	return warnings
}

// effectiveSave is the value of a save field with its CRD default of true.
func effectiveSave(save *bool) bool {
	return save == nil || *save
}

// saveWarningNeeded reports whether an update can change the outcome of
// saveFalseWarnings. Controller-runtime logs every API warning, so the
// warning must not come back on each write of the operator itself (a
// finalizer, a generated config); it is given again only when save or the
// targets change.
func saveWarningNeeded(oldSave, newSave *bool, oldTargets, newTargets []client.ObjectKey) bool {
	return effectiveSave(oldSave) != effectiveSave(newSave) || !slices.Equal(oldTargets, newTargets)
}
