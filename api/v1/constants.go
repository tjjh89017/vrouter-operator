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

// ConditionApplied is the condition type of a VRouterConfig that tells
// whether its spec is applied on the router, for kubectl wait. Status=True,
// reason ConfigApplied, when phase=Applied. Status=False otherwise: while
// phase=Applying (reason Applying), when phase=Failed (reasons such as
// ConfigFailed, ApplyTimeout, ApplyRejected, TransferFailed, ResultLost and
// ConfigTooLarge), and when phase=Pending because the config is in target
// conflict (reason TargetConflict), its VRouterTarget does not exist (reason
// TargetNotFound), its targetRef or the clusterRef of its target names
// another namespace (reason UnresolvedReference), the router is not ready
// again after an apply (reason RouterNotReady), the VM of a local KubeVirt
// target stopped after an apply (reason VMNotRunning), or a younger config
// of the target ran on the router and this one must apply again (reason
// ReapplyRequested). A new config has no Applied condition until its first
// dispatch. The condition's observedGeneration is the generation of the spec
// that the result belongs to: a reader compares it with metadata.generation
// to tell a result of the current spec from one of an older spec.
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
// reference is fixed or the object exists. It is also the reason of a
// VRouterTarget's Ready=False condition while its
// provider.proxmox.clusterRef names another namespace or the provider
// refuses the target (an in-cluster KubeVirt VM of another namespace), and
// of a VRouterConfig's Applied=False condition while its targetRef names
// another namespace or its target is refused in one of these ways: the
// controllers do not use such an object.
const ReasonUnresolvedReference = "UnresolvedReference"

// ReasonConfigNotControlled is the reason of a VRouterBinding's Ready=False
// condition when a VRouterConfig with the name that the binding generates
// for a target already exists and the binding is not its controller: it has
// no controller owner reference, another object controls it, or an earlier
// binding of the same name (another UID) controls it. The binding writes
// nothing to that config and does not delete it.
const ReasonConfigNotControlled = "ConfigNotControlled"

// ConditionReady is the condition type of a VRouterBinding. Status=True,
// reason ReconcileSucceeded, depends on spec.rollout.mode: with Disabled,
// every generated VRouterConfig was written; with FixedInterval, the
// staggered writes of the current render finished, with no check of the
// apply; with WaitForApplied, every generated VRouterConfig is Applied for
// its current generation. Status=False with reason RolloutInProgress while
// the rollout walk runs, RolloutHalted when it stops, TargetConflict when a
// generated VRouterConfig is not applied because an older one uses the same
// VRouterTarget, UnresolvedReference when a reference cannot be used,
// ConfigNotControlled when a VRouterConfig with a generated name is not
// controlled by the binding, and ReconcileError on a render or orphan
// cleanup error.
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
