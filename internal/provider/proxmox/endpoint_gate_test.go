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

package proxmox

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tjjh89017/vrouter-operator/internal/provider/endpoint"
)

// silentEndpoint accepts TCP connections on 127.0.0.1 and never answers. It
// returns the URL and the count of accepted connections.
func silentEndpoint(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int32
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return "http://" + ln.Addr().String(), &accepted
}

func gatedProvider(endpoints *endpoint.Registry, urls ...string) *Provider {
	return &Provider{
		httpClient:  GatedHTTPClient(false, endpoints, 300*time.Millisecond),
		endpoints:   urls,
		tokenID:     "id",
		tokenSecret: "secret",
		vmid:        testVMID,
		cachedNode:  testNode,
	}
}

func pingServer(t *testing.T, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc(pingPath, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"data":{}}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &calls
}

// pingPath is the path that pingServer answers.
var pingPath = fmt.Sprintf("/api2/json/nodes/%s/qemu/%d/agent/ping", testNode, testVMID)

// getPing sends a GET of pingPath through tryDo; a GET goes to the next
// endpoint after any network error.
func getPing(p *Provider) error {
	_, _, err := p.tryDo(context.Background(), http.MethodGet, pingPath, nil, safeToRepeat)
	return err
}

// should skip a silent endpoint at once after its first timeout and serve
// the request from the next endpoint, so a dead endpoint costs one timeout
// per hold and not one per request.
func TestTryDo_HeldEndpointIsSkippedForTheNext(t *testing.T) {
	silent, accepted := silentEndpoint(t)
	srv, calls := pingServer(t, http.StatusOK)
	p := gatedProvider(endpoint.NewRegistry(endpoint.Options{}), silent, srv.URL)

	if err := getPing(p); err != nil {
		t.Fatalf("first ping: %v", err)
	}
	start := time.Now()
	for range 5 {
		if err := p.agentPing(context.Background(), testNode); err != nil {
			t.Fatalf("ping: %v", err)
		}
	}
	if took := time.Since(start); took > 200*time.Millisecond {
		t.Fatalf("5 pings took %v, want the held endpoint skipped without a wait", took)
	}
	if n := accepted.Load(); n != 1 {
		t.Fatalf("the silent endpoint got %d connections, want 1", n)
	}
	if n := calls.Load(); n != 6 {
		t.Fatalf("the working endpoint served %d pings, want 6", n)
	}
}

// should report an unreachable error with the earliest retry time when every
// endpoint is held, and not dial any of them.
func TestTryDo_AllEndpointsHeldGiveTheEarliestRetry(t *testing.T) {
	first, acceptedFirst := silentEndpoint(t)
	second, acceptedSecond := silentEndpoint(t)
	p := gatedProvider(endpoint.NewRegistry(endpoint.Options{}), first, second)

	err := getPing(p)
	var u *endpoint.UnreachableError
	if !errors.As(err, &u) {
		t.Fatalf("first ping: %v, want an *UnreachableError", err)
	}
	start := time.Now()
	err = p.agentPing(context.Background(), testNode)
	var held *endpoint.UnreachableError
	if !errors.As(err, &held) || !strings.Contains(err.Error(), "all endpoints failed") {
		t.Fatalf("held ping: %v, want an *UnreachableError", err)
	}
	if took := time.Since(start); took > 50*time.Millisecond {
		t.Fatalf("held ping took %v, want it at once", took)
	}
	firstURL, _ := url.Parse(first)
	if held.Endpoint != endpoint.Key(firstURL) {
		t.Fatalf("held endpoint %q, want the first one, whose hold ends first", held.Endpoint)
	}
	if acceptedFirst.Load() != 1 || acceptedSecond.Load() != 1 {
		t.Fatalf("connections %d and %d, want one each", acceptedFirst.Load(), acceptedSecond.Load())
	}
}

// should keep an HTTP error answer as it is: an endpoint that answers is
// reachable, and the caller sees the status and the body.
func TestTryDo_HTTPErrorIsNotUnreachable(t *testing.T) {
	srv, _ := pingServer(t, http.StatusUnauthorized)
	r := endpoint.NewRegistry(endpoint.Options{})
	p := gatedProvider(r, srv.URL)
	for range 2 {
		err := p.agentPing(context.Background(), testNode)
		if err == nil || errors.Is(err, endpoint.ErrUnreachable) || !strings.Contains(err.Error(), "HTTP 401") {
			t.Fatalf("ping: %v, want the HTTP 401 error", err)
		}
	}
}
