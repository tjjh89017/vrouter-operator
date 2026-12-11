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

const (
	FinalizerName = "vrouter.kojuro.date/finalizer"
	LabelBinding  = "vrouter.kojuro.date/binding"
	LabelTarget   = "vrouter.kojuro.date/target"
)

// VRouterConfig phase constants.
const (
	PhasePending  = "Pending"
	PhaseApplying = "Applying"
	PhaseApplied  = "Applied"
	PhaseFailed   = "Failed"
)

// ConditionApplied is the condition type used for kubectl wait support.
// Status=True when phase=Applied; Status=False when phase=Failed or Applying.
const ConditionApplied = "Applied"

// ConditionApplyDeferred is True on a VRouterConfig while its dispatches cannot
// apply now and are repeated: another apply run holds the guest lock on the
// router (reason ApplyBusy), the vrouter-daemon or its connection to the
// agent is not available (reason DaemonUnavailable), or the outcome of the
// last vrouter-daemon apply is unconfirmed (reason ApplyUnconfirmed). Its
// lastTransitionTime tells since when.
const ConditionApplyDeferred = "ApplyDeferred"

// ReasonTargetConflict is the reason of a VRouterConfig's Applied=False
// condition, and of a VRouterBinding's Ready=False condition, when the
// VRouterConfig is not applied because an older VRouterConfig uses the same
// VRouterTarget. Only the oldest VRouterConfig of a target is applied.
const ReasonTargetConflict = "TargetConflict"

// ReasonUnresolvedReference is the reason of a VRouterBinding's Ready=False
// condition when the controller cannot use one of the binding's references:
// the reference names another namespace, or its object does not exist. The
// binding then creates, changes and deletes no VRouterConfig until the
// reference is fixed or the object exists.
const ReasonUnresolvedReference = "UnresolvedReference"

// ConditionReady is the condition type for VRouterBinding.
// Status=True when all VRouterConfigs were reconciled successfully; Status=False on any reconcile error.
const ConditionReady = "Ready"

// BoolValue resolves a pointer bool field to a concrete value: nil means
// "unset", so the given default is returned; otherwise the pointed-to value
// is returned. This is used for fields such as Save and CheckGuestUptime
// whose CRD default (+kubebuilder:default=true) is only applied by the API
// server when the field is entirely absent from the request.
func BoolValue(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}
