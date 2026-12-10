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
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

func readCluster(t *testing.T, c client.Reader) *vrouterv1.ProxmoxCluster {
	t.Helper()
	var pc vrouterv1.ProxmoxCluster
	if err := c.Get(t.Context(), pveKey, &pc); err != nil {
		t.Fatal(err)
	}
	return &pc
}

// testClock is a clock that moves only when the test moves it.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock() *testClock {
	return &testClock{now: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// While Proxmox is unreachable, every own write (the Synced=False condition
// with an error text that differs per call, and vmRunning=false on each
// target) starts another reconcile at once. The time of the failed attempt
// must hold the next fetch back for a full sync interval.
func TestProxmoxClusterSync_UnreachableFetchesOncePerInterval(t *testing.T) {
	pve := &syncAPI{down: true}
	srv := httptest.NewServer(pve)
	t.Cleanup(srv.Close)
	api, scheme := syncFixture(t, srv.URL)
	clock := newTestClock()
	q := &ownWriteQueue{api: api, cluster: pveKey}
	r := &ProxmoxClusterReconciler{Client: q.client(), Scheme: scheme, Now: clock.Now}
	run := func() error {
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: pveKey})
		return err
	}

	runs := q.drain(t, run)
	if got := pve.fetchCount(); got != 1 {
		t.Fatalf("fetches in one sync interval = %d after %d reconciles, want 1", got, runs)
	}
	for _, name := range []string{"r1", "r2"} {
		if readTarget(t, api, name).Status.VMRunning {
			t.Fatalf("target %s still shows a running VM after the failed sync", name)
		}
	}
	cond := meta.FindStatusCondition(readCluster(t, api).Status.Conditions, "Synced")
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "FetchFailed" {
		t.Fatalf("Synced condition = %+v, want False/FetchFailed", cond)
	}

	clock.advance(syncTestInterval - time.Second)
	q.drain(t, run)
	if got := pve.fetchCount(); got != 1 {
		t.Fatalf("fetches before the sync interval ended = %d, want 1", got)
	}

	clock.advance(time.Second)
	q.drain(t, run)
	if got := pve.fetchCount(); got != 2 {
		t.Fatalf("fetches after one more sync interval = %d, want 2", got)
	}
}

// A successful sync writes the status of each target that changed and the
// status of the cluster. Every one of these writes starts another
// reconcile, which can read the cluster as it was right after the write
// that queued it. None of these reconciles may fetch again.
func TestProxmoxClusterSync_OwnWritesStartNoSecondFetch(t *testing.T) {
	pve := &syncAPI{uptime: 100000}
	srv := httptest.NewServer(pve)
	t.Cleanup(srv.Close)
	api, scheme := syncFixture(t, srv.URL)
	clock := newTestClock()
	q := &ownWriteQueue{api: api, cluster: pveKey}
	r := &ProxmoxClusterReconciler{Client: q.client(), Scheme: scheme, Now: clock.Now}

	runs := q.drain(t, func() error {
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: pveKey})
		return err
	})
	if got := pve.fetchCount(); got != 1 {
		t.Fatalf("fetches = %d after %d reconciles, want 1", got, runs)
	}
	for _, name := range []string{"r1", "r2"} {
		if node := readTarget(t, api, name).Status.ProxmoxNode; node != "pve1" {
			t.Fatalf("target %s node = %q, want pve1", name, node)
		}
	}
	if readCluster(t, api).Status.LastSyncTime == nil {
		t.Fatal("lastSyncTime is not set after the sync")
	}
}

// A reconcile that reads a cluster copy from before the last sync must not
// fetch again, and must not write over the newer status.
func TestProxmoxClusterSync_StaleClusterCopyNeitherFetchesNorWrites(t *testing.T) {
	pve := &syncAPI{uptime: 100000}
	srv := httptest.NewServer(pve)
	t.Cleanup(srv.Close)
	api, scheme := syncFixture(t, srv.URL)
	clock := newTestClock()
	cache := &staleCache{}
	cache.freeze(t, api, &vrouterv1.ProxmoxCluster{ObjectMeta: metav1.ObjectMeta{Name: "pve", Namespace: "default"}})

	fresh := &ProxmoxClusterReconciler{Client: api, Scheme: scheme, Now: clock.Now}
	if _, err := fresh.Reconcile(t.Context(), ctrl.Request{NamespacedName: pveKey}); err != nil {
		t.Fatal(err)
	}
	synced := readCluster(t, api)

	clock.advance(time.Second)
	stale := &ProxmoxClusterReconciler{Client: cache.client(api), Scheme: scheme, Now: clock.Now}
	_, err := stale.Reconcile(t.Context(), ctrl.Request{NamespacedName: pveKey})
	if !apierrors.IsConflict(err) {
		t.Fatalf("reconcile on a stale cluster copy returned %v, want a conflict", err)
	}
	if got := pve.fetchCount(); got != 1 {
		t.Fatalf("fetches = %d, want 1: the stale copy must not start a sync", got)
	}
	if got := readCluster(t, api); got.ResourceVersion != synced.ResourceVersion {
		t.Fatalf("cluster status changed from %+v to %+v: the stale copy wrote it", synced.Status, got.Status)
	}
}

// The VRouterTarget controller writes vmRunning and the ProxmoxCluster
// controller writes the node of the same status. Each may decide from a
// copy that misses the other's last write; neither may lose the other's
// field.
func TestTargetStatus_TwoWritersKeepEachOthersFields(t *testing.T) {
	t.Run("cluster writes first, target controller decides from a stale copy", func(t *testing.T) {
		pve := &syncAPI{uptime: 100000}
		srv := httptest.NewServer(pve)
		t.Cleanup(srv.Close)
		api, scheme := syncFixture(t, srv.URL)
		stopVM(t, api, "r1")
		cache := &staleCache{}
		cache.freeze(t, api, &vrouterv1.VRouterTarget{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "default"}})

		cluster := &ProxmoxClusterReconciler{Client: api, Scheme: scheme, Now: newTestClock().Now}
		if _, err := cluster.Reconcile(t.Context(), ctrl.Request{NamespacedName: pveKey}); err != nil {
			t.Fatal(err)
		}
		target := &VRouterTargetReconciler{Client: cache.client(api), Scheme: scheme}
		req := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "r1"}}
		if _, err := target.Reconcile(t.Context(), req); err != nil && !apierrors.IsConflict(err) {
			t.Fatal(err)
		}
		cache.catchUp()
		if _, err := target.Reconcile(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		got := readTarget(t, api, "r1")
		if got.Status.ProxmoxNode != "pve1" || !got.Status.VMRunning {
			t.Fatalf("status = %+v, want node pve1 and a running VM", got.Status)
		}
	})
	t.Run("target controller writes first, cluster decides from a stale copy", func(t *testing.T) {
		pve := &syncAPI{uptime: 100000}
		srv := httptest.NewServer(pve)
		t.Cleanup(srv.Close)
		api, scheme := syncFixture(t, srv.URL)
		stopVM(t, api, "r1")
		cache := &staleCache{}
		cache.freeze(t, api, &vrouterv1.VRouterTarget{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "default"}})
		cache.freezeListsOnly()

		target := &VRouterTargetReconciler{Client: api, Scheme: scheme}
		req := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "r1"}}
		if _, err := target.Reconcile(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		cluster := &ProxmoxClusterReconciler{Client: cache.client(api), Scheme: scheme, Now: newTestClock().Now}
		if _, err := cluster.Reconcile(t.Context(), ctrl.Request{NamespacedName: pveKey}); err != nil {
			t.Fatal(err)
		}
		got := readTarget(t, api, "r1")
		if got.Status.ProxmoxNode != "pve1" || !got.Status.VMRunning {
			t.Fatalf("status = %+v, want node pve1 and a running VM", got.Status)
		}
	})
}

// A sync that sees a low uptime records the reboot in lastRebootTime. The
// VRouterTarget controller can write the same status between the read and
// the write of the sync. The reboot is seen only while the uptime is low, so
// the write conflict must not lose it.
func TestProxmoxClusterSync_DetectedRebootIsKeptOnWriteConflict(t *testing.T) {
	pve := &syncAPI{uptime: 30}
	srv := httptest.NewServer(pve)
	t.Cleanup(srv.Close)
	api, scheme := syncFixture(t, srv.URL)
	stopVM(t, api, "r1")

	var once sync.Once
	otherWriter := func(ctx context.Context, c client.Client, obj client.Object) {
		if obj.GetName() != "r1" {
			return
		}
		once.Do(func() {
			var tgt vrouterv1.VRouterTarget
			if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &tgt); err != nil {
				t.Error(err)
				return
			}
			tgt.Status.VMRunning = true
			if err := c.Status().Update(ctx, &tgt); err != nil {
				t.Error(err)
			}
		})
	}
	cl := interceptor.NewClient(api, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if _, ok := obj.(*vrouterv1.VRouterTarget); ok {
				otherWriter(ctx, c, obj)
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if _, ok := obj.(*vrouterv1.VRouterTarget); ok {
				otherWriter(ctx, c, obj)
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
	clock := newTestClock()
	r := &ProxmoxClusterReconciler{Client: cl, Scheme: scheme, Now: clock.Now}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: pveKey}); err != nil {
		t.Fatal(err)
	}
	got := readTarget(t, api, "r1")
	if got.Status.LastRebootTime == nil {
		t.Fatalf("lastRebootTime is not set: the reboot seen by the sync was lost; status %+v", got.Status)
	}
	if !got.Status.VMRunning || got.Status.ProxmoxNode != "pve1" {
		t.Fatalf("status = %+v, want the other writer's vmRunning and node pve1", got.Status)
	}
}
