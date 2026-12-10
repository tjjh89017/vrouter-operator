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

package kubevirt

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// testClock is a clock the test moves by hand. It is safe for concurrent use.
type testClock struct{ nanos atomic.Int64 }

func newTestClock() *testClock {
	c := &testClock{}
	c.nanos.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	return c
}

func (c *testClock) Now() time.Time          { return time.Unix(0, c.nanos.Load()).UTC() }
func (c *testClock) Advance(d time.Duration) { c.nanos.Add(int64(d)) }

// newEvictTestCache returns a cache on clock, and a reader that holds the
// "remote" kubeconfig Secret in namespace "tenant" under keys "kubeconfig"
// and "other".
func newEvictTestCache(t *testing.T, clock *testClock) (*RemoteClientCache, client.Client) {
	t.Helper()
	scheme := newRemoteTestScheme(t)
	secret := kubeconfigSecret("https://a.example.com")
	secret.Data["other"] = []byte(kubeconfigYAML("https://b.example.com", "", ""))
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	cache := NewRemoteClientCache(scheme)
	cache.now = clock.Now
	return cache, cl
}

func mustGet(t *testing.T, cache *RemoteClientCache, cl client.Reader, ref vrouterv1.SecretKeyRef) Clients {
	t.Helper()
	clients, err := cache.Get(t.Context(), cl, "tenant", ref)
	if err != nil {
		t.Fatalf("Get(%s) error = %v", ref.Key, err)
	}
	return clients
}

func TestNewRemoteClientCache_SetsIdleEviction(t *testing.T) {
	cache := NewRemoteClientCache(newRemoteTestScheme(t))
	if cache.idleTTL != RemoteClientIdleTTL || cache.sweepInterval != RemoteClientSweepInterval {
		t.Fatalf("idleTTL, sweepInterval = %v, %v; want %v, %v",
			cache.idleTTL, cache.sweepInterval, RemoteClientIdleTTL, RemoteClientSweepInterval)
	}
	if cache.sweepInterval >= cache.idleTTL {
		t.Fatalf("sweepInterval %v must be shorter than idleTTL %v", cache.sweepInterval, cache.idleTTL)
	}
}

// should remove an entry that no Get used for the idle time.
func TestRemoteClientCache_EvictsIdleEntry(t *testing.T) {
	clock := newTestClock()
	cache, cl := newEvictTestCache(t, clock)
	mustGet(t, cache, cl, remoteRef)

	clock.Advance(cache.idleTTL)
	if n := cache.EvictIdle(clock.Now()); n != 1 {
		t.Fatalf("EvictIdle() = %d, want 1", n)
	}
	if len(cache.entries) != 0 {
		t.Fatalf("cache has %d entries after the idle time, want 0", len(cache.entries))
	}
}

// should keep an entry that a Get used within the idle time, while an idle
// entry next to it is removed.
func TestRemoteClientCache_KeepsUsedEntry(t *testing.T) {
	clock := newTestClock()
	cache, cl := newEvictTestCache(t, clock)
	other := vrouterv1.SecretKeyRef{Name: "remote", Key: "other"}
	mustGet(t, cache, cl, other)
	clock.Advance(time.Minute)
	mustGet(t, cache, cl, remoteRef)

	clock.Advance(cache.idleTTL - time.Minute)
	if n := cache.EvictIdle(clock.Now()); n != 1 {
		t.Fatalf("EvictIdle() = %d, want 1 (the idle entry only)", n)
	}
	if _, ok := cache.entries[remoteKey{namespace: "tenant", name: "remote", key: "kubeconfig"}]; !ok {
		t.Fatalf("the entry used within the idle time was removed")
	}
	if _, ok := cache.entries[remoteKey{namespace: "tenant", name: "remote", key: "other"}]; ok {
		t.Fatalf("the idle entry is still cached")
	}
}

// should restart the idle time when a Get returns a cached entry.
func TestRemoteClientCache_UseResetsIdleTime(t *testing.T) {
	clock := newTestClock()
	cache, cl := newEvictTestCache(t, clock)
	first := mustGet(t, cache, cl, remoteRef)

	clock.Advance(cache.idleTTL - time.Minute)
	if second := mustGet(t, cache, cl, remoteRef); second.RestConfig != first.RestConfig {
		t.Fatalf("Get() rebuilt the clients, want the cached entry")
	}
	clock.Advance(2 * time.Minute)
	if n := cache.EvictIdle(clock.Now()); n != 0 {
		t.Fatalf("EvictIdle() = %d one minute after the idle time of the first Get, want 0", n)
	}
	if len(cache.entries) != 1 {
		t.Fatalf("cache has %d entries, want 1", len(cache.entries))
	}
}

// should build a new entry without an error on the first Get after an
// eviction.
func TestRemoteClientCache_RebuildAfterEviction(t *testing.T) {
	clock := newTestClock()
	cache, cl := newEvictTestCache(t, clock)
	first := mustGet(t, cache, cl, remoteRef)

	clock.Advance(cache.idleTTL)
	cache.EvictIdle(clock.Now())
	rebuilt := mustGet(t, cache, cl, remoteRef)
	if rebuilt.RestConfig == first.RestConfig {
		t.Fatalf("Get() after eviction returned the evicted clients, want a new build")
	}
	if rebuilt.RestConfig.Host != "https://a.example.com" || rebuilt.Reader == nil || rebuilt.Clientset == nil {
		t.Fatalf("rebuilt clients = %+v, want a full set for https://a.example.com", rebuilt)
	}
	clock.Advance(cache.idleTTL - time.Second)
	if n := cache.EvictIdle(clock.Now()); n != 0 {
		t.Fatalf("EvictIdle() = %d before the rebuilt entry was idle, want 0", n)
	}
}

// should leave the clients that a caller already holds working after their
// entry is evicted.
func TestRemoteClientCache_EvictionKeepsHeldClientsWorking(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(ts.Close)
	clock := newTestClock()
	cache, cl := newEvictTestCache(t, clock)
	secret := kubeconfigSecret(ts.URL)
	secret.Data["kubeconfig"] = []byte(kubeconfigYAML(ts.URL, "    insecure-skip-tls-verify: true", ""))
	if err := cl.Update(t.Context(), secret); err != nil {
		t.Fatalf("update secret: %v", err)
	}
	held := mustGet(t, cache, cl, remoteRef)

	clock.Advance(cache.idleTTL)
	if n := cache.EvictIdle(clock.Now()); n != 1 {
		t.Fatalf("EvictIdle() = %d, want 1", n)
	}
	body, err := held.Clientset.CoreV1().RESTClient().Get().AbsPath("/healthz").DoRaw(t.Context())
	if err != nil || string(body) != "ok" {
		t.Fatalf("clientset request with held clients after eviction = %q, %v; want ok", body, err)
	}
	// The pod exec builds its connection from RestConfig at call time, so
	// the held RestConfig must still reach the server.
	cs, err := kubernetes.NewForConfig(held.RestConfig)
	if err != nil {
		t.Fatalf("build clientset from held RestConfig after eviction: %v", err)
	}
	body, err = cs.CoreV1().RESTClient().Get().AbsPath("/healthz").DoRaw(t.Context())
	if err != nil || string(body) != "ok" {
		t.Fatalf("request from held RestConfig after eviction = %q, %v; want ok", body, err)
	}
}

// should be safe when Get and EvictIdle run at the same time (run with -race).
func TestRemoteClientCache_ParallelGetAndEvict(t *testing.T) {
	clock := newTestClock()
	cache, cl := newEvictTestCache(t, clock)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var sweeps sync.WaitGroup
	sweeps.Go(func() {
		for ctx.Err() == nil {
			clock.Advance(cache.idleTTL / 3)
			cache.EvictIdle(clock.Now())
		}
	})
	var gets sync.WaitGroup
	for i := range 4 {
		ref := remoteRef
		if i%2 == 1 {
			ref.Key = "other"
		}
		gets.Go(func() {
			for range 50 {
				if _, err := cache.Get(ctx, cl, "tenant", ref); err != nil {
					t.Errorf("Get(%s) error = %v", ref.Key, err)
					return
				}
			}
		})
	}
	gets.Wait()
	cancel()
	sweeps.Wait()
	if len(cache.entries) > 2 {
		t.Fatalf("cache has %d entries, want at most 2", len(cache.entries))
	}
}

// should evict idle entries on each sweep while it runs.
func TestRemoteClientCache_StartSweeps(t *testing.T) {
	clock := newTestClock()
	cache, cl := newEvictTestCache(t, clock)
	cache.sweepInterval = time.Millisecond
	mustGet(t, cache, cl, remoteRef)
	clock.Advance(cache.idleTTL)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- cache.Start(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Start() = %v after cancel, want nil", err)
		}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		cache.mu.Lock()
		n := len(cache.entries)
		cache.mu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("idle entry still cached 5s after Start, want it evicted by a sweep")
		}
		time.Sleep(time.Millisecond)
	}
}

// should return nil when its context is cancelled, so the manager can stop.
func TestRemoteClientCache_StartStopsOnCancel(t *testing.T) {
	cache := NewRemoteClientCache(newRemoteTestScheme(t))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- cache.Start(ctx) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start() = %v after cancel, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("Start() did not return within 5s of the context cancel")
	}
}

// should run on every replica: the sweep only frees memory of its own
// process and writes nothing to the cluster.
func TestRemoteClientCache_NoLeaderElection(t *testing.T) {
	if NewRemoteClientCache(newRemoteTestScheme(t)).NeedLeaderElection() {
		t.Fatalf("NeedLeaderElection() = true, want false")
	}
}
