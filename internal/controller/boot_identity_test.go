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
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

const (
	bootA = "6f1c1f4e-2b0a-4c39-9d4e-0c5a3b7e9f21"
	bootB = "0b9d6a52-7f3e-4e8a-a1c2-5d6e7f809a1b"
)

// bootRead is the answer of one BootID call.
type bootRead struct {
	id       string
	bootTime time.Time
	err      error
}

// fakeBootProvider is a KubeVirt-like provider that reports a running state
// and answers BootID calls in order, repeating the last answer.
type fakeBootProvider struct {
	running bool
	reads   []bootRead
	calls   int
}

func (p *fakeBootProvider) IsVMRunning(context.Context) (bool, error) { return p.running, nil }
func (p *fakeBootProvider) CheckReady(context.Context) error          { return nil }
func (p *fakeBootProvider) ExecScript(context.Context, string, string, bool) (int64, error) {
	return 0, errors.New("not used")
}
func (p *fakeBootProvider) GetExecStatus(context.Context, int64) (*providertypes.ExecStatus, error) {
	return nil, errors.New("not used")
}
func (p *fakeBootProvider) BootID(context.Context) (string, time.Time, error) {
	r := p.reads[min(p.calls, len(p.reads)-1)]
	p.calls++
	return r.id, r.bootTime, r.err
}

func remoteTarget(status vrouterv1.VRouterTargetStatus) *vrouterv1.VRouterTarget {
	return &vrouterv1.VRouterTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "default"},
		Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
			Type: vrouterv1.ProviderKubeVirt,
			KubeVirt: &vrouterv1.KubeVirtConfig{
				Name: "vm1",
				Kubeconfig: &vrouterv1.KubeconfigRef{
					SecretRef: vrouterv1.SecretKeyRef{Name: "remote", Key: "kubeconfig"},
				},
			},
		}},
		Status: status,
	}
}

func newTargetReconciler(t *testing.T, target *vrouterv1.VRouterTarget,
	configs ...client.Object) (*VRouterTargetReconciler, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := vrouterv1.AddToScheme(scheme); err != nil {
		t.Fatalf("register scheme: %v", err)
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(configs, target)...).
		WithStatusSubresource(&vrouterv1.VRouterTarget{}).Build()
	return &VRouterTargetReconciler{Client: cl, Scheme: scheme}, cl
}

// pollOnce runs one poll of the stored target r1 with prov, as a reconcile
// that read the target from the API, and returns the stored target after it.
func pollOnce(t *testing.T, r *VRouterTargetReconciler, cl client.Client, prov *fakeBootProvider) *vrouterv1.VRouterTarget {
	t.Helper()
	key := k8stypes.NamespacedName{Name: "r1", Namespace: "default"}
	var target vrouterv1.VRouterTarget
	if err := cl.Get(t.Context(), key, &target); err != nil {
		t.Fatalf("get target: %v", err)
	}
	res, err := r.poll(t.Context(), &target, prov)
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if res.RequeueAfter != vmRunningPollInterval {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, vmRunningPollInterval)
	}
	var got vrouterv1.VRouterTarget
	if err := cl.Get(t.Context(), key, &got); err != nil {
		t.Fatalf("get target: %v", err)
	}
	return &got
}

// should record the first boot ID of a target without a reboot time, so an
// Applied config does not run again on the first poll or after an upgrade.
func TestPoll_FirstBootIDRecordsWithoutReboot(t *testing.T) {
	r, cl := newTargetReconciler(t, remoteTarget(vrouterv1.VRouterTargetStatus{VMRunning: true}))
	prov := &fakeBootProvider{running: true, reads: []bootRead{{id: bootA, bootTime: time.Unix(1000, 0)}}}

	got := pollOnce(t, r, cl, prov)
	if got.Status.BootID != bootA {
		t.Fatalf("bootID = %q, want %q", got.Status.BootID, bootA)
	}
	if got.Status.LastRebootTime != nil {
		t.Fatalf("lastRebootTime = %v, want none on the first observation", got.Status.LastRebootTime)
	}
}

// should set lastRebootTime to the start of the new boot when the boot ID
// changes.
func TestPoll_NewBootIDSetsRebootTime(t *testing.T) {
	r, cl := newTargetReconciler(t, remoteTarget(vrouterv1.VRouterTargetStatus{VMRunning: true, BootID: bootA}))
	boot := time.Unix(5000, 400_000_000)
	prov := &fakeBootProvider{running: true, reads: []bootRead{{id: bootB, bootTime: boot}}}

	got := pollOnce(t, r, cl, prov)
	if got.Status.BootID != bootB {
		t.Fatalf("bootID = %q, want %q", got.Status.BootID, bootB)
	}
	if got.Status.LastRebootTime == nil || !got.Status.LastRebootTime.Equal(&metav1.Time{Time: time.Unix(5000, 0)}) {
		t.Fatalf("lastRebootTime = %v, want %v", got.Status.LastRebootTime, time.Unix(5000, 0))
	}
}

// should change nothing while the boot ID stays the same, whatever boot time
// the read derives: a guest clock step, a live migration, a restart of the
// guest agent or of the operator, and a failed read in between keep the boot
// ID, and a step of the operator clock moves only the derived boot time.
func TestPoll_SameBootChangesNothing(t *testing.T) {
	recorded := metav1.NewTime(time.Unix(1000, 0))
	start := vrouterv1.VRouterTargetStatus{VMRunning: true, BootID: bootA, LastRebootTime: &recorded}
	tests := map[string][]bootRead{
		"guest or operator clock step": {
			{id: bootA, bootTime: time.Unix(900, 0)},
			{id: bootA, bootTime: time.Unix(4000, 0)},
		},
		"live migration handover": {
			{err: errors.New("no running virt-launcher pod for VMI ns/vm1")},
			{id: bootA, bootTime: time.Unix(901, 0)},
		},
		"guest agent restart": {
			{err: errors.New("QGA error: Guest agent is not responding")},
			{id: bootA, bootTime: time.Unix(900, 0)},
		},
		"failed reads": {
			{err: context.DeadlineExceeded},
			{err: errors.New("read guest boot ID: boot ID output has 1 lines, want 2")},
		},
	}
	for name, reads := range tests {
		t.Run(name, func(t *testing.T) {
			r, cl := newTargetReconciler(t, remoteTarget(*start.DeepCopy()))
			var before vrouterv1.VRouterTarget
			if err := cl.Get(t.Context(), k8stypes.NamespacedName{Name: "r1", Namespace: "default"}, &before); err != nil {
				t.Fatalf("get target: %v", err)
			}
			for i, read := range reads {
				// A new reconciler and provider for each poll is an operator
				// restart between the polls: only the status carries over.
				prov := &fakeBootProvider{running: true, reads: []bootRead{read}}
				got := pollOnce(t, r, cl, prov)
				if got.ResourceVersion != before.ResourceVersion {
					t.Fatalf("poll %d wrote the status: %+v", i, got.Status)
				}
				r = &VRouterTargetReconciler{Client: cl, Scheme: r.Scheme}
			}
		})
	}
}

// should read no boot ID of a stopped VM and keep the recorded one, so the
// next boot still shows as a change.
func TestPoll_StoppedVMKeepsBootID(t *testing.T) {
	r, cl := newTargetReconciler(t, remoteTarget(vrouterv1.VRouterTargetStatus{VMRunning: true, BootID: bootA}))
	prov := &fakeBootProvider{running: false, reads: []bootRead{{id: bootB}}}

	got := pollOnce(t, r, cl, prov)
	if prov.calls != 0 {
		t.Fatalf("BootID calls = %d, want 0 for a stopped VM", prov.calls)
	}
	if got.Status.VMRunning || got.Status.BootID != bootA {
		t.Fatalf("status = %+v, want vmRunning false and bootID %q kept", got.Status, bootA)
	}
}

// should read the boot ID once per poll of a remote target, and never for a
// local KubeVirt target, which the VMI watch covers.
func TestPoll_BootIDCallsPerPoll(t *testing.T) {
	remote := remoteTarget(vrouterv1.VRouterTargetStatus{VMRunning: true, BootID: bootA})
	r, cl := newTargetReconciler(t, remote)
	prov := &fakeBootProvider{running: true, reads: []bootRead{{id: bootA}}}
	pollOnce(t, r, cl, prov)
	if prov.calls != 1 {
		t.Fatalf("remote target: BootID calls = %d, want 1", prov.calls)
	}

	local := remoteTarget(vrouterv1.VRouterTargetStatus{VMRunning: true})
	local.Spec.Provider.KubeVirt.Kubeconfig = nil
	r, cl = newTargetReconciler(t, local)
	prov = &fakeBootProvider{running: true, reads: []bootRead{{id: bootB}}}
	got := pollOnce(t, r, cl, prov)
	if prov.calls != 0 || got.Status.BootID != "" {
		t.Fatalf("local target: BootID calls = %d, bootID = %q; want 0 and none", prov.calls, got.Status.BootID)
	}
}

// should move lastRebootTime forward by at least one second, also when the
// new boot time does not pass the stored value in whole seconds.
func TestRecordBoot_RebootTimeOnlyMovesForward(t *testing.T) {
	stored := metav1.NewTime(time.Unix(2000, 0))
	tests := map[string]struct {
		bootTime time.Time
		want     time.Time
	}{
		"later boot":                 {bootTime: time.Unix(3000, 0), want: time.Unix(3000, 0)},
		"earlier boot (clock moved)": {bootTime: time.Unix(1500, 0), want: time.Unix(2001, 0)},
		"same second":                {bootTime: time.Unix(2000, 900_000_000), want: time.Unix(2001, 0)},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			status := vrouterv1.VRouterTargetStatus{BootID: bootA, LastRebootTime: stored.DeepCopy()}
			if !recordBoot(&status, bootB, tt.bootTime, nil) {
				t.Fatalf("recordBoot reported no change")
			}
			if !status.LastRebootTime.Time.Equal(tt.want) {
				t.Fatalf("lastRebootTime = %v, want %v", status.LastRebootTime.Time, tt.want)
			}
		})
	}
}

// countingOKProvider counts dispatches; each script exits with code 0.
type countingOKProvider struct{ execCount int }

func (p *countingOKProvider) IsVMRunning(context.Context) (bool, error) { return true, nil }
func (p *countingOKProvider) CheckReady(context.Context) error          { return nil }
func (p *countingOKProvider) ExecScript(context.Context, string, string, bool) (int64, error) {
	p.execCount++
	return int64(100 + p.execCount), nil
}
func (p *countingOKProvider) GetExecStatus(context.Context, int64) (*providertypes.ExecStatus, error) {
	return &providertypes.ExecStatus{Exited: true}, nil
}

// appliedConfig is a config whose generation 1 is Applied.
func appliedConfig(handled *metav1.Time) *vrouterv1.VRouterConfig {
	return &vrouterv1.VRouterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "default", Generation: 1},
		Spec: vrouterv1.VRouterConfigSpec{
			TargetRef: vrouterv1.NameRef{Name: "r1"},
			Config:    "set system host-name test",
		},
		Status: vrouterv1.VRouterConfigStatus{
			Phase:                 vrouterv1.PhaseApplied,
			ObservedGeneration:    1,
			LastRebootHandledTime: handled,
		},
	}
}

// reconcileUntilDone runs dispatchOrPoll until it has nothing to do, at most
// four times, and returns the number of dispatches.
func reconcileUntilDone(t *testing.T, cfg *vrouterv1.VRouterConfig, target *vrouterv1.VRouterTarget) int {
	t.Helper()
	r, _ := newFakeReconciler(t, cfg)
	prov := &countingOKProvider{}
	for range 4 {
		res, err := r.dispatchOrPoll(t.Context(), cfg, prov, target)
		if err != nil {
			t.Fatalf("dispatchOrPoll: %v", err)
		}
		if res.RequeueAfter == 0 {
			break
		}
	}
	return prov.execCount
}

// should apply an Applied config once when the target records a new boot,
// and not again for the same boot.
func TestBootChange_ForcesOneReapply(t *testing.T) {
	boot := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
	cfg := appliedConfig(nil)
	target := remoteTarget(vrouterv1.VRouterTargetStatus{BootID: bootB, LastRebootTime: &boot})

	if n := reconcileUntilDone(t, cfg, target); n != 1 {
		t.Fatalf("dispatches = %d, want 1", n)
	}
	if cfg.Status.Phase != vrouterv1.PhaseApplied {
		t.Fatalf("phase = %q, want Applied", cfg.Status.Phase)
	}
	if n := reconcileUntilDone(t, cfg, target); n != 0 {
		t.Fatalf("second round: dispatches = %d, want 0 for the same boot", n)
	}
}

// should not apply again when only the first boot ID was recorded.
func TestBootFirstObservation_NoReapply(t *testing.T) {
	cfg := appliedConfig(nil)
	target := remoteTarget(vrouterv1.VRouterTargetStatus{BootID: bootA})
	if n := reconcileUntilDone(t, cfg, target); n != 0 {
		t.Fatalf("dispatches = %d, want 0", n)
	}
}

// should not apply a second time for a boot when the config already applied
// in that boot on its own (its CheckReady failed while the guest booted)
// before the target poll saw the new boot ID; a boot after that apply still
// forces one.
func TestBootChange_AfterApplyInSameBoot_NoSecondApply(t *testing.T) {
	cfg := appliedConfig(nil)
	cfg.Status.Phase = vrouterv1.PhasePending
	target := remoteTarget(vrouterv1.VRouterTargetStatus{BootID: bootA})
	if n := reconcileUntilDone(t, cfg, target); n != 1 {
		t.Fatalf("apply after the router came back: dispatches = %d, want 1", n)
	}
	dispatched := cfg.Status.LastRebootHandledTime
	if dispatched == nil {
		t.Fatalf("lastRebootHandledTime not stamped")
	}

	// The next poll sees the boot that started before that apply.
	boot := metav1.NewTime(dispatched.Add(-30 * time.Second))
	target.Status.BootID, target.Status.LastRebootTime = bootB, &boot
	if n := reconcileUntilDone(t, cfg, target); n != 0 {
		t.Fatalf("boot before the apply: dispatches = %d, want 0", n)
	}

	// A later reboot of the guest still forces one apply.
	later := metav1.NewTime(dispatched.Add(30 * time.Second))
	target.Status.BootID, target.Status.LastRebootTime = bootA, &later
	if n := reconcileUntilDone(t, cfg, target); n != 1 {
		t.Fatalf("boot after the apply: dispatches = %d, want 1", n)
	}
}

// should keep the stamp of local KubeVirt targets (lastRebootTime, as
// before), and stamp the dispatch time for the targets with reboot
// detection: Proxmox, and a remote target with or without a boot ID.
func TestRebootHandledTime_PerTargetKind(t *testing.T) {
	reboot := metav1.NewTime(time.Unix(1000, 0))
	now := time.Unix(5000, 0)

	local := remoteTarget(vrouterv1.VRouterTargetStatus{LastRebootTime: &reboot, BootID: bootA})
	local.Spec.Provider.KubeVirt.Kubeconfig = nil
	if got := rebootHandledTime(local, now); got == nil || !got.Equal(&reboot) {
		t.Fatalf("local KubeVirt: rebootHandledTime = %v, want lastRebootTime %v", got, reboot)
	}

	proxmox := proxmoxTargetR1()
	proxmox.Status.LastRebootTime = &reboot
	targets := map[string]*vrouterv1.VRouterTarget{"proxmox": proxmox}
	for name, bootID := range map[string]string{"remote with boot ID": bootA, "remote without boot ID": ""} {
		targets[name] = remoteTarget(vrouterv1.VRouterTargetStatus{LastRebootTime: &reboot, BootID: bootID})
	}
	for name, target := range targets {
		if got := rebootHandledTime(target, now); got == nil || !got.Time.Equal(now) {
			t.Fatalf("%s: rebootHandledTime = %v, want the dispatch time %v", name, got, now)
		}
	}
}

// configFor is a config of target r1 whose last dispatch stamped handled.
func configFor(name string, handled *metav1.Time) *vrouterv1.VRouterConfig {
	cfg := appliedConfig(handled)
	cfg.Name = name
	return cfg
}

// should set lastRebootTime with the first boot ID when a config of the
// target was dispatched before that boot started: the guest rebooted before
// the first successful read, and a save: false config was lost.
func TestPoll_FirstBootIDAfterEarlierDispatchSetsReboot(t *testing.T) {
	dispatched := metav1.NewTime(time.Unix(1000, 0))
	inBoot := metav1.NewTime(time.Unix(3000, 0))
	r, cl := newTargetReconciler(t, remoteTarget(vrouterv1.VRouterTargetStatus{VMRunning: true}),
		configFor("c1", &inBoot), configFor("c2", &dispatched), configFor("c3", nil))
	prov := &fakeBootProvider{running: true, reads: []bootRead{{id: bootA, bootTime: time.Unix(2000, 0)}}}

	got := pollOnce(t, r, cl, prov)
	if got.Status.BootID != bootA {
		t.Fatalf("bootID = %q, want %q", got.Status.BootID, bootA)
	}
	if got.Status.LastRebootTime == nil || !got.Status.LastRebootTime.Time.Equal(time.Unix(2000, 0)) {
		t.Fatalf("lastRebootTime = %v, want the boot time %v", got.Status.LastRebootTime, time.Unix(2000, 0))
	}
}

// should set no lastRebootTime with the first boot ID when the configs were
// dispatched in the current boot, or carry no dispatch stamp (an operator
// version without boot IDs stamps none for a remote target), or belong to
// another target. This is the first poll after an upgrade.
func TestPoll_FirstBootIDAfterUpgradeSetsNoReboot(t *testing.T) {
	inBoot := metav1.NewTime(time.Unix(3000, 0))
	beforeBoot := metav1.NewTime(time.Unix(1000, 0))
	other := configFor("other", &beforeBoot)
	other.Spec.TargetRef.Name = "r2"
	r, cl := newTargetReconciler(t, remoteTarget(vrouterv1.VRouterTargetStatus{VMRunning: true}),
		configFor("c1", &inBoot), configFor("c2", nil), other)
	prov := &fakeBootProvider{running: true, reads: []bootRead{{id: bootA, bootTime: time.Unix(2000, 0)}}}

	got := pollOnce(t, r, cl, prov)
	if got.Status.BootID != bootA || got.Status.LastRebootTime != nil {
		t.Fatalf("status = %+v, want bootID %q and no lastRebootTime", got.Status, bootA)
	}
}

// should never move lastRebootTime back with a first boot ID: a CRD without
// the bootID field drops the ID on every write, so each poll is a first
// record, and the boot time it derives can be a second earlier than the
// stored one.
func TestRecordBoot_FirstIDNeverMovesRebootTimeBack(t *testing.T) {
	stored := metav1.NewTime(time.Unix(2000, 0))
	dispatched := metav1.NewTime(time.Unix(1000, 0))
	for _, bootTime := range []time.Time{time.Unix(2000, 300_000_000), time.Unix(1999, 0)} {
		status := vrouterv1.VRouterTargetStatus{LastRebootTime: stored.DeepCopy()}
		recordBoot(&status, bootA, bootTime, &dispatched)
		if !status.LastRebootTime.Equal(&stored) {
			t.Fatalf("boot at %v: lastRebootTime = %v, want %v kept", bootTime, status.LastRebootTime, stored)
		}
	}
}

// should record nothing when the configs of the target cannot be listed, so
// the next poll decides the first boot ID again.
func TestPoll_FirstBootIDListErrorChangesNothing(t *testing.T) {
	r, cl := newTargetReconciler(t, remoteTarget(vrouterv1.VRouterTargetStatus{VMRunning: true}))
	r.Client = interceptor.NewClient(cl.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			return errors.New("cache not synced")
		},
	})
	prov := &fakeBootProvider{running: true, reads: []bootRead{{id: bootA, bootTime: time.Unix(2000, 0)}}}

	got := pollOnce(t, r, cl, prov)
	if got.Status.BootID != "" {
		t.Fatalf("bootID = %q, want none after a failed list", got.Status.BootID)
	}
}

// should apply a config once again when the guest rebooted after the config
// applied and before the target read its first boot ID.
func TestBootMissedBeforeFirstRead_ForcesOneReapply(t *testing.T) {
	cfg := appliedConfig(nil)
	cfg.Status.Phase = vrouterv1.PhasePending
	if n := reconcileUntilDone(t, cfg, remoteTarget(vrouterv1.VRouterTargetStatus{})); n != 1 {
		t.Fatalf("first apply: dispatches = %d, want 1", n)
	}
	stamp := cfg.Status.LastRebootHandledTime
	if stamp == nil {
		t.Fatalf("the dispatch to a target without a boot ID stamped no time")
	}

	stored := cfg.DeepCopy()
	stored.ResourceVersion = ""
	r, cl := newTargetReconciler(t, remoteTarget(vrouterv1.VRouterTargetStatus{VMRunning: true}), stored)
	reboot := stamp.Add(30 * time.Second)
	got := pollOnce(t, r, cl, &fakeBootProvider{running: true, reads: []bootRead{{id: bootB, bootTime: reboot}}})
	if got.Status.LastRebootTime == nil {
		t.Fatalf("lastRebootTime not set for the boot after the dispatch")
	}

	if n := reconcileUntilDone(t, cfg, got); n != 1 {
		t.Fatalf("after the missed reboot: dispatches = %d, want 1", n)
	}
	if n := reconcileUntilDone(t, cfg, got); n != 0 {
		t.Fatalf("same boot again: dispatches = %d, want 0", n)
	}
}

// should not dispatch a config that a target conflict blocks when the remote
// target reboots, and should apply the active config of the target once.
func TestBootChange_TargetConflictBlocksReapply(t *testing.T) {
	handled := metav1.NewTime(conflictEpoch.Add(time.Hour))
	older := conflictConfig("older", 0)
	older.Status = vrouterv1.VRouterConfigStatus{
		Phase: vrouterv1.PhaseApplied, ObservedGeneration: 1, LastRebootHandledTime: &handled,
	}
	younger := conflictConfig("younger", 1)
	r, cl := newFakeReconciler(t, older, younger)
	target := remoteTarget(vrouterv1.VRouterTargetStatus{BootID: bootA})
	prov := &countingOKProvider{}

	run := func(name string) {
		t.Helper()
		for range 4 {
			cfg := fetchConfig(t, cl, name)
			res, err := r.dispatchOrPoll(t.Context(), cfg, prov, target)
			if err != nil {
				t.Fatalf("dispatchOrPoll %s: %v", name, err)
			}
			if res.RequeueAfter == 0 {
				return
			}
		}
	}

	run("younger")
	run("older")
	if prov.execCount != 0 {
		t.Fatalf("before the reboot: dispatches = %d, want 0", prov.execCount)
	}
	expectTargetConflict(t, fetchConfig(t, cl, "younger"), "older")

	reboot := metav1.NewTime(handled.Add(time.Minute))
	target.Status.BootID, target.Status.LastRebootTime = bootB, &reboot
	run("younger")
	if prov.execCount != 0 {
		t.Fatalf("blocked config after the reboot: dispatches = %d, want 0", prov.execCount)
	}
	expectTargetConflict(t, fetchConfig(t, cl, "younger"), "older")

	run("older")
	run("older")
	run("younger")
	if prov.execCount != 1 {
		t.Fatalf("after the reboot: dispatches = %d, want 1 (the active config only)", prov.execCount)
	}
	if got := fetchConfig(t, cl, "older"); got.Status.Phase != vrouterv1.PhaseApplied {
		t.Fatalf("older: phase %q, want Applied", got.Status.Phase)
	}
}

// should not count a config in another namespace whose targetRef names this
// target: a config admitted with the webhooks off can reference a target in
// another namespace, and the controller does not apply it, so its dispatch
// time from before says nothing about the boots of this target.
func TestPoll_FirstBootIDIgnoresConfigOfOtherNamespace(t *testing.T) {
	dispatched := metav1.NewTime(time.Unix(1000, 0))
	remote := configFor("c1", &dispatched)
	remote.Namespace = "tenant"
	remote.Spec.TargetRef.Namespace = "default"
	r, cl := newTargetReconciler(t, remoteTarget(vrouterv1.VRouterTargetStatus{VMRunning: true}), remote)
	prov := &fakeBootProvider{running: true, reads: []bootRead{{id: bootA, bootTime: time.Unix(2000, 0)}}}

	got := pollOnce(t, r, cl, prov)
	if got.Status.BootID != bootA || got.Status.LastRebootTime != nil {
		t.Fatalf("bootID = %q, lastRebootTime = %v; want %q and no reboot", got.Status.BootID,
			got.Status.LastRebootTime, bootA)
	}
}

// should not count a config in the target's namespace whose targetRef names
// a target of the same name in another namespace.
func TestPoll_FirstBootIDIgnoresSameNameInOtherNamespace(t *testing.T) {
	dispatched := metav1.NewTime(time.Unix(1000, 0))
	elsewhere := configFor("c1", &dispatched)
	elsewhere.Spec.TargetRef.Namespace = "tenant"
	r, cl := newTargetReconciler(t, remoteTarget(vrouterv1.VRouterTargetStatus{VMRunning: true}), elsewhere)
	prov := &fakeBootProvider{running: true, reads: []bootRead{{id: bootA, bootTime: time.Unix(2000, 0)}}}

	got := pollOnce(t, r, cl, prov)
	if got.Status.BootID != bootA || got.Status.LastRebootTime != nil {
		t.Fatalf("status = %+v, want bootID %q and no lastRebootTime", got.Status, bootA)
	}
}
