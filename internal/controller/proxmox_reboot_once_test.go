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
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

func proxmoxTargetR1() *vrouterv1.VRouterTarget {
	return &vrouterv1.VRouterTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "default"},
		Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
			Type: vrouterv1.ProviderProxmox, Proxmox: &vrouterv1.ProxmoxConfig{VMID: 100, ClusterRef: vrouterv1.NameRef{Name: "pve"}},
		}},
	}
}

// rebootDispatch runs the dispatch of an Applied config after the reboot
// that target records, at the given time, and returns the config after it.
func rebootDispatch(t *testing.T, target *vrouterv1.VRouterTarget, at time.Time) *vrouterv1.VRouterConfig {
	t.Helper()
	cfg := appliedLocalConfig()
	r, cl := newFakeReconciler(t, cfg)
	r.Now = func() time.Time { return at }
	if !dispatchDue(cfg, target) {
		t.Fatal("the recorded reboot does not force an apply")
	}
	if _, err := r.dispatchOrPoll(t.Context(), cfg, staticPidProvider{pid: 9}, target); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	got := fetchConfig(t, cl, "c1")
	if got.Status.ExecPID != 9 {
		t.Fatalf("execPID = %d, want the dispatch of pid 9", got.Status.ExecPID)
	}
	// The script ran to success.
	got.Status.ExecPID = 0
	got.Status.Phase = vrouterv1.PhaseApplied
	return got
}

// One hard restart at t0. The guest kernel starts 15 s after the QEMU
// process. Sync 1 (t0+20 s) sees only the Proxmox uptime: the guest agent is
// not up yet. The config applies at t0+40 s, once the router is ready. Sync 2
// (t0+80 s) sees both uptimes; the guest uptime gives a boot time 15 s after
// the stored one. That is the same boot, which the apply at t0+40 s already
// handled: it must not force a second apply.
func TestProxmoxOneHardRestart_OneApply(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	target := proxmoxTargetR1()

	sync1 := targetSyncResult{boots: []bootObservation{{at: t0.Add(20 * time.Second), uptime: 20 * time.Second}}}
	sync1.apply(target)
	cfg := rebootDispatch(t, target, t0.Add(40*time.Second))

	sync2 := targetSyncResult{boots: []bootObservation{
		{at: t0.Add(80 * time.Second), uptime: 80 * time.Second},
		{at: t0.Add(80 * time.Second), uptime: 65 * time.Second},
	}}
	sync2.apply(target)
	if dispatchDue(cfg, target) {
		t.Errorf("one restart forces a second apply: handled=%s, lastRebootTime=%s",
			cfg.Status.LastRebootHandledTime.UTC(), target.Status.LastRebootTime.UTC())
	}
}

// A soft reboot of the guest after the apply is a new boot and forces one
// new apply.
func TestProxmoxRebootAfterApply_Applies(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	target := proxmoxTargetR1()

	sync1 := targetSyncResult{boots: []bootObservation{{at: t0.Add(20 * time.Second), uptime: 20 * time.Second}}}
	sync1.apply(target)
	cfg := rebootDispatch(t, target, t0.Add(40*time.Second))

	// The guest reboots at t0+60 s; the QEMU process keeps running.
	sync2 := targetSyncResult{boots: []bootObservation{
		{at: t0.Add(80 * time.Second), uptime: 80 * time.Second},
		{at: t0.Add(80 * time.Second), uptime: 20 * time.Second},
	}}
	sync2.apply(target)
	if !dispatchDue(cfg, target) {
		t.Errorf("a reboot after the apply forces no apply: handled=%s, lastRebootTime=%s",
			cfg.Status.LastRebootHandledTime.UTC(), target.Status.LastRebootTime.UTC())
	}
}
