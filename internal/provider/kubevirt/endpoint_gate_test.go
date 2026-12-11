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
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	kubevirtv1 "kubevirt.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/tjjh89017/vrouter-operator/internal/provider/endpoint"
)

// gatedRemoteClients returns the clients that a gated cache builds for a
// kubeconfig whose server is ts.
func gatedRemoteClients(t *testing.T, ts *httptest.Server, r *endpoint.Registry, timeout time.Duration) Clients {
	t.Helper()
	return gatedRemoteClientsFor(t, ts.URL, r, timeout)
}

// gatedRemoteClientsFor is gatedRemoteClients for the API server at
// serverURL.
func gatedRemoteClientsFor(t *testing.T, serverURL string, r *endpoint.Registry, timeout time.Duration) Clients {
	t.Helper()
	scheme := newRemoteTestScheme(t)
	secret := kubeconfigSecret(serverURL)
	secret.Data["kubeconfig"] = []byte(kubeconfigYAML(serverURL, "    insecure-skip-tls-verify: true", ""))
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	cache := NewRemoteClientCache(scheme).WithEndpoints(r)
	cache.requestTimeout = timeout
	cache.execTimeout = timeout
	clients, err := cache.Get(t.Context(), cl, "tenant", remoteRef)
	if err != nil {
		t.Fatalf("cache.Get() error = %v", err)
	}
	return clients
}

// countingHangingServer is hangingServer that counts the requests it got.
func countingHangingServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	release := make(chan struct{})
	ts := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		n.Add(1)
		waitUntilGone(r, release)
	}))
	t.Cleanup(func() {
		close(release)
		ts.Close()
	})
	return ts, &n
}

// should bound a request to a remote API server that never answers, hold the
// server, and fail the next request at once without sending it.
func TestRemoteClients_SilentServerIsHeld(t *testing.T) {
	ts, requests := countingHangingServer(t)
	clients := gatedRemoteClients(t, ts, endpoint.NewRegistry(endpoint.Options{}), 300*time.Millisecond)
	key := client.ObjectKey{Namespace: "ns", Name: "vm1"}

	start := time.Now()
	err := clients.Reader.Get(t.Context(), key, &kubevirtv1.VirtualMachineInstance{})
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("VMI Get took %v, want it bounded by the request timeout", took)
	}
	var u *endpoint.UnreachableError
	if !errors.As(err, &u) || !strings.HasPrefix(u.Endpoint, "https://127.0.0.1:") {
		t.Fatalf("VMI Get error = %v, want an *UnreachableError for the API server", err)
	}
	start = time.Now()
	if err := clients.Reader.Get(t.Context(), key, &kubevirtv1.VirtualMachineInstance{}); !errors.Is(err, endpoint.ErrUnreachable) {
		t.Fatalf("second VMI Get error = %v, want unreachable", err)
	}
	if took := time.Since(start); took > 50*time.Millisecond {
		t.Fatalf("held request took %v, want it at once", took)
	}
	if n := requests.Load(); n != 1 {
		t.Fatalf("the server got %d requests, want 1", n)
	}
}

// should hold the server when a pod exec upgrade gets no connection within
// the connect bound, and fail the next exec at once.
func TestRemoteExec_NoConnectionIsHeld(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int32
	var conns []net.Conn
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			conns = append(conns, c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
		for _, c := range conns {
			_ = c.Close()
		}
	})
	reg := endpoint.NewRegistry(endpoint.Options{ConnectTimeout: 200 * time.Millisecond})
	clients := gatedRemoteClientsFor(t, "https://"+ln.Addr().String(), reg, 30*time.Second)
	p := New(clients, "vm1", "ns")

	start := time.Now()
	_, _, err = p.execInPod(t.Context(), "ns", "virt-launcher-vm1", []string{"true"})
	var u *endpoint.UnreachableError
	if !errors.As(err, &u) || u.Cause != "no connection within 200ms" {
		t.Fatalf("exec error = %v, want unreachable with cause %q", err, "no connection within 200ms")
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("exec took %v, want it bounded by the connect bound", took)
	}
	start = time.Now()
	if _, _, err := p.execInPod(t.Context(), "ns", "virt-launcher-vm1", []string{"true"}); !errors.Is(err, endpoint.ErrUnreachable) {
		t.Fatalf("second exec error = %v, want unreachable", err)
	}
	if took := time.Since(start); took > 50*time.Millisecond {
		t.Fatalf("held exec took %v, want it at once", took)
	}
	if n := accepted.Load(); n != 1 {
		t.Fatalf("the server got %d connections, want 1", n)
	}
}

// should not hold the server when a pod exec upgrade on a connection gets no
// answer before the exec deadline: the API server answers the upgrade only
// once the kubelet does, and a slow kubelet is no dead API server.
func TestRemoteExec_UnansweredUpgradeOnAConnectionIsNotHeld(t *testing.T) {
	ts, requests := countingHangingServer(t)
	reg := endpoint.NewRegistry(endpoint.Options{})
	clients := gatedRemoteClients(t, ts, reg, 300*time.Millisecond)
	p := New(clients, "vm1", "ns")

	for range 2 {
		_, _, err := p.execInPod(t.Context(), "ns", "virt-launcher-vm1", []string{"true"})
		if err == nil || errors.Is(err, endpoint.ErrUnreachable) {
			t.Fatalf("exec error = %v, want the deadline error, not unreachable", err)
		}
	}
	if n := requests.Load(); n != 2 {
		t.Fatalf("the server got %d requests, want 2: the first exec must not hold it", n)
	}
}

// should keep an API error answer of a remote server as it is: the server
// answers, so it is not held and the next request is sent.
func TestRemoteClients_ErrorAnswerIsNotHeld(t *testing.T) {
	var requests atomic.Int32
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403,` +
			`"message":"forbidden"}`))
	}))
	t.Cleanup(ts.Close)
	clients := gatedRemoteClients(t, ts, endpoint.NewRegistry(endpoint.Options{}), time.Second)
	for i := range 2 {
		before := requests.Load()
		err := clients.Reader.Get(t.Context(), client.ObjectKey{Namespace: "ns", Name: "vm1"}, &kubevirtv1.VirtualMachineInstance{})
		if err == nil || errors.Is(err, endpoint.ErrUnreachable) {
			t.Fatalf("VMI Get %d error = %v, want the error of the answer", i+1, err)
		}
		if requests.Load() == before {
			t.Fatalf("VMI Get %d sent no request: a server that answers is held", i+1)
		}
	}
}

// should send no request to a held remote API server from a provider built
// without probes, also after the hold and also for the API discovery of the
// client, and use the server again once a provider that probes gets an
// answer.
func TestRemoteClients_WithoutProbesWaitsForAProbe(t *testing.T) {
	var requests atomic.Int32
	var silent atomic.Bool
	silent.Store(true)
	stop := make(chan struct{})
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if silent.Load() {
			waitUntilGone(r, stop)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`))
	}))
	t.Cleanup(ts.Close)
	t.Cleanup(func() { close(stop) })
	now := time.Now()
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	r := endpoint.NewRegistry(endpoint.Options{Now: clock})
	clients := gatedRemoteClients(t, ts, r, 300*time.Millisecond)
	config := New(clients, "vm1", "ns").WithoutEndpointProbes()
	if _, err := config.IsVMRunning(t.Context()); !errors.Is(err, endpoint.ErrUnreachable) {
		t.Fatalf("first IsVMRunning() error = %v, want unreachable", err)
	}
	silent.Store(false)
	mu.Lock()
	now = now.Add(10 * time.Minute)
	mu.Unlock()
	sent := requests.Load()
	if _, err := config.IsVMRunning(t.Context()); !errors.Is(err, endpoint.ErrUnreachable) {
		t.Fatalf("IsVMRunning() without probes after the hold: %v, want unreachable", err)
	}
	if _, _, err := config.execInPod(t.Context(), "ns", "virt-launcher-vm1", []string{"true"}); !errors.Is(err, endpoint.ErrUnreachable) {
		t.Fatalf("exec without probes after the hold: %v, want unreachable", err)
	}
	if n := requests.Load() - sent; n != 0 {
		t.Fatalf("a provider without probes sent %d requests to a held server", n)
	}
	// The target poll probes; the server answers, so the config's provider
	// sends its requests again.
	if _, err := New(clients, "vm1", "ns").IsVMRunning(t.Context()); errors.Is(err, endpoint.ErrUnreachable) {
		t.Fatalf("probe of the server that answers again: %v", err)
	}
	if _, err := config.IsVMRunning(t.Context()); errors.Is(err, endpoint.ErrUnreachable) {
		t.Fatalf("IsVMRunning() without probes after the probe answered: %v", err)
	}
}

// waitUntilGone waits until the client ends r or stop is closed. It reads
// the body first and puts a copy back for a later handler: the server
// cancels the context of a request only once its body was read, so a
// handler that waits on an unread POST body would never end, and the
// server's Close would wait for it for ever.
func waitUntilGone(r *http.Request, stop <-chan struct{}) {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	select {
	case <-r.Context().Done():
	case <-stop:
	}
}
