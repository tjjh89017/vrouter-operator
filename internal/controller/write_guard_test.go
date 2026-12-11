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
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

var touches atomic.Int32

// touch changes a label of obj, as another writer, so that every copy read
// before has an old resourceVersion.
func touch(t *testing.T, c client.Client, obj client.Object) {
	t.Helper()
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatal(err)
	}
	obj.SetLabels(map[string]string{"touched": strconv.Itoa(int(touches.Add(1)))})
	if err := c.Update(t.Context(), obj); err != nil {
		t.Fatal(err)
	}
}

// The node and reboot time of a sync belong to the VM the sync looked at.
// When the newer copy of the target names another VM, of the same cluster
// or of another one, the result is not written on it.
func TestRecordTargetSync_NewerCopyOfAnotherVMGetsNoWrite(t *testing.T) {
	cases := map[string]func(p *vrouterv1.ProxmoxConfig){
		"another VMID":    func(p *vrouterv1.ProxmoxConfig) { p.VMID = 999 },
		"another cluster": func(p *vrouterv1.ProxmoxConfig) { p.ClusterRef = vrouterv1.NameRef{Name: "other"} },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			api, scheme := syncFixture(t, "http://127.0.0.1:0")
			stale := readTarget(t, api, "r1")
			newer := readTarget(t, api, "r1")
			change(newer.Spec.Provider.Proxmox)
			if err := api.Update(t.Context(), newer); err != nil {
				t.Fatal(err)
			}
			r := &ProxmoxClusterReconciler{Client: api, Scheme: scheme}
			boot := bootObservation{at: time.Now(), uptime: 30 * time.Second}
			err := r.recordTargetSync(t.Context(), readCluster(t, api), stale,
				targetSyncResult{node: "pve1", boots: []bootObservation{boot}})
			if !apierrors.IsConflict(err) {
				t.Fatalf("recordTargetSync returned %v, want the conflict", err)
			}
			got := readTarget(t, api, "r1")
			if got.Status.ProxmoxNode != "" || got.Status.LastRebootTime != nil {
				t.Fatalf("status = %+v, want no node and no reboot time on another VM", got.Status)
			}
		})
	}
}

// The result of a poll belongs to the attempt that made it. When the newer
// copy of the cluster shows a later attempt, the result is not written.
func TestRecordSyncResult_NewerCopyWithLaterAttemptGetsNoWrite(t *testing.T) {
	api, scheme := syncFixture(t, "http://127.0.0.1:0")
	attempt := metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	stale := readCluster(t, api)
	stale.Status.LastAttemptTime = &attempt
	if err := api.Status().Update(t.Context(), stale); err != nil {
		t.Fatal(err)
	}
	newer := readCluster(t, api)
	later := metav1.NewTime(attempt.Add(time.Minute))
	newer.Status.LastAttemptTime = &later
	if err := api.Status().Update(t.Context(), newer); err != nil {
		t.Fatal(err)
	}

	r := &ProxmoxClusterReconciler{Client: api, Scheme: scheme}
	synced := metav1.NewTime(attempt.Add(time.Second))
	err := r.recordSyncResult(t.Context(), stale, attempt, "record sync result", metav1.Condition{
		Type: conditionSynced, Status: metav1.ConditionTrue, Reason: "SyncSucceeded", Message: "polled",
	}, &synced)
	if !apierrors.IsConflict(err) {
		t.Fatalf("recordSyncResult returned %v, want the conflict", err)
	}
	got := readCluster(t, api)
	if got.Status.LastSyncTime != nil || meta.FindStatusCondition(got.Status.Conditions, conditionSynced) != nil {
		t.Fatalf("status = %+v, want no result of the older attempt", got.Status)
	}
}

func TestSyncWait_ClockRule(t *testing.T) {
	const interval = time.Minute
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *metav1.Time { t := metav1.NewTime(now.Add(d)); return &t }
	cases := []struct {
		name    string
		status  vrouterv1.ProxmoxClusterStatus
		wantMax time.Duration
		wantMin time.Duration
	}{
		{name: "no poll yet", wantMax: 0},
		{name: "attempt 20s ago", status: vrouterv1.ProxmoxClusterStatus{LastAttemptTime: at(-20 * time.Second)},
			wantMin: 40 * time.Second, wantMax: 40 * time.Second},
		{name: "later of attempt and sync counts", status: vrouterv1.ProxmoxClusterStatus{
			LastSyncTime: at(-50 * time.Second), LastAttemptTime: at(-20 * time.Second)},
			wantMin: 40 * time.Second, wantMax: 40 * time.Second},
		{name: "interval passed", status: vrouterv1.ProxmoxClusterStatus{LastAttemptTime: at(-interval)}, wantMax: 0},
		{name: "stamp two intervals in the future", status: vrouterv1.ProxmoxClusterStatus{
			LastAttemptTime: at(2 * interval)}, wantMax: 0},
		{name: "stamp less than one interval in the future", status: vrouterv1.ProxmoxClusterStatus{
			LastAttemptTime: at(interval / 2)}, wantMin: 1, wantMax: interval},
	}
	for _, c := range cases {
		got := syncWait(&c.status, interval, now)
		if got < c.wantMin || got > c.wantMax {
			t.Errorf("%s: wait = %v, want between %v and %v", c.name, got, c.wantMin, c.wantMax)
		}
	}
}

// After a conflict, writeStatusFact reads newer copies. A cache that has not
// caught up returns the copy with the rejected resourceVersion; that copy is
// skipped, and the fact is written on the first newer one.
func TestWriteStatusFact_SkipsCopyWithRejectedVersion(t *testing.T) {
	api, _ := syncFixture(t, "http://127.0.0.1:0")
	stale := readTarget(t, api, "r1")
	touch(t, api, &vrouterv1.VRouterTarget{ObjectMeta: stale.ObjectMeta})

	var mu sync.Mutex
	lagging := 2
	c := interceptor.NewClient(api, interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			mu.Lock()
			defer mu.Unlock()
			if tgt, ok := obj.(*vrouterv1.VRouterTarget); ok && lagging > 0 {
				lagging--
				stale.DeepCopyInto(tgt)
				return nil
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	})

	var retried []string
	err := writeStatusFact(t.Context(), c, stale.DeepCopy(), "record fact", func(tgt *vrouterv1.VRouterTarget, retry bool) bool {
		if retry {
			retried = append(retried, tgt.ResourceVersion)
		}
		tgt.Status.ProxmoxNode = "pve1"
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, rv := range retried {
		if rv == stale.ResourceVersion {
			t.Fatalf("the fact was set on the copy with the rejected resourceVersion %s; copies seen %v", rv, retried)
		}
	}
	if len(retried) != 1 || readTarget(t, api, "r1").Status.ProxmoxNode != "pve1" {
		t.Fatalf("copies seen on retry %v, node %q; want one newer copy and node pve1",
			retried, readTarget(t, api, "r1").Status.ProxmoxNode)
	}
}

// The poll of a remote target writes vmRunning, bootID and lastRebootTime
// in one status write. A conflict drops it and polls again soon; the next
// poll reads the boot ID again and takes the same decision: no reboot is
// lost and none counts twice.
func TestPoll_BootWriteConflictLeadsToTheSameDecision(t *testing.T) {
	staleRead := func(t *testing.T, cl client.Client) *vrouterv1.VRouterTarget {
		t.Helper()
		var stale vrouterv1.VRouterTarget
		key := k8stypes.NamespacedName{Name: "r1", Namespace: "default"}
		if err := cl.Get(t.Context(), key, &stale); err != nil {
			t.Fatal(err)
		}
		touch(t, cl, &vrouterv1.VRouterTarget{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "default"}})
		return &stale
	}
	pollConflict := func(t *testing.T, r *VRouterTargetReconciler, cl client.Client, prov *fakeBootProvider) {
		t.Helper()
		before := pollRead(t, cl)
		res, err := r.poll(t.Context(), staleRead(t, cl), prov)
		if err != nil || res.RequeueAfter != pollAfterWriteConflict {
			t.Fatalf("poll on a stale copy returned (%+v, %v), want RequeueAfter %v and no error",
				res, err, pollAfterWriteConflict)
		}
		after := pollRead(t, cl)
		if after.Status.BootID != before.Status.BootID || !after.Status.LastRebootTime.Equal(before.Status.LastRebootTime) {
			t.Fatalf("status after the conflict = %+v, want it unchanged from %+v", after.Status, before.Status)
		}
	}

	t.Run("changed boot ID", func(t *testing.T) {
		r, cl := newTargetReconciler(t, remoteTarget(vrouterv1.VRouterTargetStatus{VMRunning: true, BootID: bootA}))
		prov := &fakeBootProvider{running: true, reads: []bootRead{{id: bootB, bootTime: time.Unix(5000, 0)}}}
		pollConflict(t, r, cl, prov)
		got := pollOnce(t, r, cl, prov)
		if got.Status.BootID != bootB || got.Status.LastRebootTime == nil || !got.Status.LastRebootTime.Time.Equal(time.Unix(5000, 0)) {
			t.Fatalf("status = %+v, want boot ID B and the reboot at the boot time", got.Status)
		}
		again := pollOnce(t, r, cl, prov)
		if !again.Status.LastRebootTime.Equal(got.Status.LastRebootTime) {
			t.Fatalf("a further poll moved lastRebootTime to %v: the reboot counts twice", again.Status.LastRebootTime)
		}
	})

	t.Run("first boot ID after an earlier dispatch", func(t *testing.T) {
		dispatched := metav1.NewTime(time.Unix(1000, 0))
		r, cl := newTargetReconciler(t, remoteTarget(vrouterv1.VRouterTargetStatus{VMRunning: true}),
			configFor("c1", &dispatched))
		prov := &fakeBootProvider{running: true, reads: []bootRead{{id: bootA, bootTime: time.Unix(2000, 0)}}}
		pollConflict(t, r, cl, prov)
		got := pollOnce(t, r, cl, prov)
		if got.Status.BootID != bootA || got.Status.LastRebootTime == nil || !got.Status.LastRebootTime.Time.Equal(time.Unix(2000, 0)) {
			t.Fatalf("status = %+v, want boot ID A and the reboot at the boot time", got.Status)
		}
	})

	t.Run("first boot ID, the config applied in this boot meanwhile", func(t *testing.T) {
		dispatched := metav1.NewTime(time.Unix(1000, 0))
		r, cl := newTargetReconciler(t, remoteTarget(vrouterv1.VRouterTargetStatus{VMRunning: true}),
			configFor("c1", &dispatched))
		prov := &fakeBootProvider{running: true, reads: []bootRead{{id: bootA, bootTime: time.Unix(2000, 0)}}}
		pollConflict(t, r, cl, prov)

		var cfg vrouterv1.VRouterConfig
		if err := cl.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "c1"}, &cfg); err != nil {
			t.Fatal(err)
		}
		inBoot := metav1.NewTime(time.Unix(3000, 0))
		cfg.Status.LastRebootHandledTime = &inBoot
		if err := cl.Update(t.Context(), &cfg); err != nil {
			t.Fatal(err)
		}
		got := pollOnce(t, r, cl, prov)
		if got.Status.BootID != bootA || got.Status.LastRebootTime != nil {
			t.Fatalf("status = %+v, want boot ID A and no reboot: the apply in this boot covers it", got.Status)
		}
	})
}

// A status write of the poll that fails for another reason than a conflict
// is returned, so the controller retries it with its rate limiter.
func TestPoll_WriteErrorOtherThanConflictIsReturned(t *testing.T) {
	r, cl := newTargetReconciler(t, remoteTarget(vrouterv1.VRouterTargetStatus{VMRunning: true, BootID: bootA}))
	unavailable := apierrors.NewServiceUnavailable("etcd is down")
	r.Client = interceptor.NewClient(cl.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object,
			opts ...client.SubResourceUpdateOption) error {
			return unavailable
		},
	})
	prov := &fakeBootProvider{running: true, reads: []bootRead{{id: bootB, bootTime: time.Unix(5000, 0)}}}
	if _, err := r.poll(t.Context(), pollRead(t, cl), prov); !errors.Is(err, unavailable) {
		t.Fatalf("poll returned %v, want the write error", err)
	}
}

func pollRead(t *testing.T, cl client.Client) *vrouterv1.VRouterTarget {
	t.Helper()
	var tgt vrouterv1.VRouterTarget
	if err := cl.Get(t.Context(), k8stypes.NamespacedName{Name: "r1", Namespace: "default"}, &tgt); err != nil {
		t.Fatal(err)
	}
	return &tgt
}

// Each poll of a remote target reads the boot ID once. Its own status write
// starts no further poll through the watch of the target; the next poll
// comes from the requeue of the poll.
func TestPoll_OwnStatusWriteStartsNoExtraBootRead(t *testing.T) {
	r, cl := newTargetReconciler(t, remoteTarget(vrouterv1.VRouterTargetStatus{VMRunning: true}))
	prov := &fakeBootProvider{running: true, reads: []bootRead{{id: bootA, bootTime: time.Unix(1000, 0)}}}

	before := pollRead(t, cl)
	after := pollOnce(t, r, cl, prov)
	if after.ResourceVersion == before.ResourceVersion {
		t.Fatal("the first poll did not write the boot ID")
	}
	if targetSpecChanged.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}) {
		t.Fatal("the own status write passes the watch of the target and starts another poll at once")
	}
	if prov.calls != 1 {
		t.Fatalf("boot ID reads after one poll = %d, want 1", prov.calls)
	}

	pollOnce(t, r, cl, prov)
	if prov.calls != 2 {
		t.Fatalf("boot ID reads after the requeued poll = %d, want 2", prov.calls)
	}
}

// The ProxmoxCluster controller writes the whole status of its Proxmox
// targets. It must keep a field of another writer that is in its copy, for
// example a boot ID.
func TestProxmoxClusterSync_KeepsBootIDInTargetStatus(t *testing.T) {
	pve := &syncAPI{uptime: 100000}
	srv := httptest.NewServer(pve)
	t.Cleanup(srv.Close)
	api, scheme := syncFixture(t, srv.URL)
	tgt := readTarget(t, api, "r1")
	tgt.Status.BootID = bootA
	if err := api.Status().Update(t.Context(), tgt); err != nil {
		t.Fatal(err)
	}
	r := &ProxmoxClusterReconciler{Client: api, Scheme: scheme, Now: newTestClock().Now}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: pveKey}); err != nil {
		t.Fatal(err)
	}
	got := readTarget(t, api, "r1")
	if got.Status.ProxmoxNode != "pve1" || got.Status.BootID != bootA {
		t.Fatalf("status = %+v, want node pve1 and the boot ID kept", got.Status)
	}
}
