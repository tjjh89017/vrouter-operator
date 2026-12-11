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
	"sigs.k8s.io/controller-runtime/pkg/client"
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
//
// earliestDispatch is called only for the first ID of the target. It returns
// the earliest LastRebootHandledTime of the target's configs; an error leaves
// the status unchanged, so the next poll tries again.
func observeBoot(ctx context.Context, prov provider.Provider, target *vrouterv1.VRouterTarget,
	earliestDispatch func() (*metav1.Time, error)) bool {
	if !isRemoteKubeVirt(target) {
		return false
	}
	bi, ok := prov.(providertypes.BootIdentifier)
	if !ok {
		return false
	}
	log := logf.FromContext(ctx)
	id, bootTime, err := bi.BootID(ctx)
	if err != nil {
		log.V(1).Info("guest boot ID not read, will read again at the next poll", "reason", err.Error())
		return false
	}
	var dispatched *metav1.Time
	if target.Status.BootID == "" {
		if dispatched, err = earliestDispatch(); err != nil {
			log.V(1).Info("configs of the target not listed, will record the boot ID at the next poll",
				"reason", err.Error())
			return false
		}
	}
	return recordBoot(&target.Status, id, bootTime, dispatched)
}

// recordBoot stores the boot ID id, read from a guest whose boot started at
// bootTime, and reports whether status changed.
//
// A different ID than the recorded one is a new boot and sets LastRebootTime,
// which the VRouterConfig controller turns into one forced re-apply. Several
// boots between two polls count as one. LastRebootTime only moves forward, by
// at least one second, because the API keeps whole seconds and a value that
// does not pass the stored one would not force a re-apply.
//
// The first ID of a target sets LastRebootTime only when a config of the
// target was dispatched before this boot started (earliestDispatch, the
// earliest dispatch stamp of its configs, is before bootTime): that dispatch
// ran in an earlier boot whose end no poll saw, for example when the guest
// rebooted before the first successful read. Otherwise the apply of the
// current generation covers the current boot: a config dispatched in this
// boot, a config not dispatched yet, or a config from an operator version
// without boot IDs, which stamps no dispatch time for a remote target. Such
// an Applied config must not run again. The first ID never moves
// LastRebootTime back: a CRD without the bootID field drops the ID on every
// write, so each poll is a first record, and its boot time can come out a
// second earlier than the stored one.
func recordBoot(status *vrouterv1.VRouterTargetStatus, id string, bootTime time.Time,
	earliestDispatch *metav1.Time) bool {
	rebootTime := bootTime.Truncate(time.Second)
	prev := status.LastRebootTime
	switch status.BootID {
	case id:
		return false
	case "":
		status.BootID = id
		if earliestDispatch != nil && earliestDispatch.Time.Before(rebootTime) &&
			(prev == nil || rebootTime.After(prev.Time)) {
			t := metav1.NewTime(rebootTime)
			status.LastRebootTime = &t
		}
		return true
	}
	status.BootID = id
	if prev != nil && !rebootTime.After(prev.Time) {
		rebootTime = prev.Add(time.Second)
	}
	t := metav1.NewTime(rebootTime)
	status.LastRebootTime = &t
	return true
}

// rebootHandledTime is the value a dispatch at now stamps into the config's
// LastRebootHandledTime.
//
// For a target with reboot detection (Proxmox, and a VM in a remote KubeVirt
// cluster) it is the later of LastRebootTime and now. A dispatch runs in the
// boot that is current at now, so every boot that started before now is
// handled by it. This keeps a boot to one apply when the boot is recorded
// after the dispatch, or recorded twice:
//   - the config applied again on its own after the restart (its CheckReady
//     failed while the guest booted, which resets an Applied config to
//     Pending) before the reboot was recorded;
//   - a Proxmox sync records a hard restart from the uptime of the QEMU
//     process before the guest agent answers, and a later sync of the same
//     boot reads the guest uptime, which counts from the kernel start, later
//     by the firmware and boot loader time.
//
// For a remote KubeVirt target the stamp is also the dispatch time that the
// first boot ID of a target is compared with.
//
// Other targets record no reboot time and stamp LastRebootTime, as before.
func rebootHandledTime(target *vrouterv1.VRouterTarget, now time.Time) *metav1.Time {
	last := target.Status.LastRebootTime
	if !isRemoteKubeVirt(target) && target.Spec.Provider.Type != vrouterv1.ProviderProxmox {
		return last
	}
	if last != nil && !last.Time.Before(now) {
		return last
	}
	t := metav1.NewTime(now)
	return &t
}

// earliestDispatch returns the earliest LastRebootHandledTime of the
// VRouterConfigs that reference target, or nil when none has one. It reads
// the configs from the cache and matches them by the resolved targetRef, the
// same key the one-config-per-target rule uses. A config of another
// namespace that names target is not applied and does not count.
func earliestDispatch(ctx context.Context, reader client.Reader, target *vrouterv1.VRouterTarget) (*metav1.Time, error) {
	configs, err := listAllConfigs(ctx, reader)
	if err != nil {
		return nil, err
	}
	key := client.ObjectKeyFromObject(target)
	var earliest *metav1.Time
	for i := range configs {
		cfg := &configs[i]
		stamp := cfg.Status.LastRebootHandledTime
		if configTarget(cfg) != key || crossNamespaceTargetRef(cfg) || stamp == nil {
			continue
		}
		if earliest == nil || stamp.Before(earliest) {
			earliest = stamp
		}
	}
	return earliest, nil
}
