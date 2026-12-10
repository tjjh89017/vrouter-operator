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
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// observeBoot reads the guest boot identity of a running VM in a remote
// KubeVirt cluster and records it in target.Status. It reports whether the
// status changed.
//
// Only remote VMs need it: no VMI event reaches the operator from a remote
// cluster, so a restart between two polls leaves no other trace. A local
// KubeVirt VM is covered by the VMI watch and costs no guest call here.
//
// A failed read (agent not up yet, a migration handover, a timeout) changes
// nothing and is not an error: the next poll reads again, and a boot that
// was missed meanwhile still shows as a changed ID.
func observeBoot(ctx context.Context, prov provider.Provider, target *vrouterv1.VRouterTarget) bool {
	if !isRemoteKubeVirt(target) {
		return false
	}
	bi, ok := prov.(providertypes.BootIdentifier)
	if !ok {
		return false
	}
	id, bootTime, err := bi.BootID(ctx)
	if err != nil {
		logf.FromContext(ctx).V(1).Info("guest boot ID not read, will read again at the next poll",
			"reason", err.Error())
		return false
	}
	return recordBoot(&target.Status, id, bootTime)
}

// recordBoot stores the boot ID id, read from a guest whose boot started at
// bootTime, and reports whether status changed.
//
// The first ID recorded (a new target, or a target from an operator version
// without boot IDs) only sets BootID: the apply of the current generation
// covers the current boot, and an Applied config must not run again. A
// different ID is a new boot and sets LastRebootTime, which the VRouterConfig
// controller turns into one forced re-apply. Several boots between two polls
// count as one.
//
// LastRebootTime only moves forward, by at least one second, because the API
// keeps whole seconds and a value that does not pass the stored one would not
// force a re-apply.
func recordBoot(status *vrouterv1.VRouterTargetStatus, id string, bootTime time.Time) bool {
	switch status.BootID {
	case id:
		return false
	case "":
		status.BootID = id
		return true
	}
	status.BootID = id
	rebootTime := bootTime.Truncate(time.Second)
	if prev := status.LastRebootTime; prev != nil && !rebootTime.After(prev.Time) {
		rebootTime = prev.Add(time.Second)
	}
	t := metav1.NewTime(rebootTime)
	status.LastRebootTime = &t
	return true
}

// rebootHandledTime is the value a dispatch at now stamps into the config's
// LastRebootHandledTime.
//
// For a target with a boot ID it is the later of LastRebootTime and now. A
// dispatch runs in the boot that is current at now, so every boot that
// started before now is handled by it. This keeps a boot to one apply when
// the config applied again on its own after the restart (its CheckReady
// failed while the guest booted, which resets an Applied config to Pending)
// before the target poll saw the new boot ID.
//
// Other targets stamp LastRebootTime, as before.
func rebootHandledTime(target *vrouterv1.VRouterTarget, now time.Time) *metav1.Time {
	last := target.Status.LastRebootTime
	if !isRemoteKubeVirt(target) || target.Status.BootID == "" {
		return last
	}
	if last != nil && !last.Time.Before(now) {
		return last
	}
	t := metav1.NewTime(now)
	return &t
}
