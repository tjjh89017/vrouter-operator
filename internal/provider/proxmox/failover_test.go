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
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tjjh89017/vrouter-operator/internal/provider/endpoint"
)

// lostAnswerServer reads each request and closes the connection without an
// answer, like an endpoint that proxied the request to the guest and then
// lost the connection. It counts the agent execs it got.
func lostAnswerServer(t *testing.T, execs *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/agent/exec") {
			execs.Add(1)
		}
		c, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = c.Close()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// answeringServer answers every agent exec with a pid and every other
// request with empty data. It counts the agent execs and the requests.
func answeringServer(t *testing.T, execs, requests *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		requests.Add(1)
		if strings.HasSuffix(r.URL.Path, "/agent/exec") {
			execs.Add(1)
			_, _ = w.Write([]byte(`{"data":{"pid":4242}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":null}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func failoverProvider(client *http.Client, urls ...string) *Provider {
	return &Provider{
		httpClient: client, endpoints: urls,
		tokenID: "id", tokenSecret: "secret", vmid: testVMID, cachedNode: testNode,
	}
}

// should not send an agent exec to the next endpoint after the first one got
// it and lost the answer: both endpoints reach the same guest, and the
// command would run twice. The call fails; the controller handles it as an
// exec whose result is lost.
func TestTryDo_PostThatReachedAnEndpointIsNotSentAgain(t *testing.T) {
	for name, client := range map[string]*http.Client{
		"without a gate": {Timeout: 2 * time.Second},
		"with a gate":    GatedHTTPClient(false, endpoint.NewRegistry(endpoint.Options{}), 2*time.Second),
	} {
		t.Run(name, func(t *testing.T) {
			var execs, requests atomic.Int32
			first := lostAnswerServer(t, &execs)
			second := answeringServer(t, &execs, &requests)
			p := failoverProvider(client, first.URL, second.URL)
			pid, err := p.agentExec(context.Background(), testNode, []string{"/bin/vbash", "/root/x.sh"})
			if err == nil {
				t.Fatalf("agentExec() = pid %d and no error, want the error of the lost answer", pid)
			}
			if n := execs.Load(); n != 1 {
				t.Fatalf("one agentExec call started the guest command %d times, want 1", n)
			}
			if n := requests.Load(); n != 0 {
				t.Fatalf("the second endpoint got %d requests, want 0", n)
			}
		})
	}
}

// should send a POST to the next endpoint when the first one refused the
// connection: the request reached no endpoint.
func TestTryDo_PostFailsOverAfterADialFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := "http://" + ln.Addr().String()
	_ = ln.Close()
	var execs, requests atomic.Int32
	second := answeringServer(t, &execs, &requests)
	p := failoverProvider(GatedHTTPClient(false, endpoint.NewRegistry(endpoint.Options{}), 2*time.Second), refused, second.URL)
	pid, err := p.agentExec(context.Background(), testNode, []string{"/bin/vbash", "/root/x.sh"})
	if err != nil || pid != 4242 || execs.Load() != 1 {
		t.Fatalf("agentExec() = %d, %v with %d execs; want 4242, nil, 1", pid, err, execs.Load())
	}
	// The refused endpoint is now held; the next POST skips it without a
	// connection and goes to the second endpoint as well.
	if _, err := p.agentExec(context.Background(), testNode, []string{"/bin/true"}); err != nil || execs.Load() != 2 {
		t.Fatalf("agentExec() past a held endpoint: %v with %d execs; want nil, 2", err, execs.Load())
	}
}

// should send a GET to the next endpoint after the first one lost the
// answer: a GET has no effect on the guest.
func TestTryDo_GetFailsOverAfterALostAnswer(t *testing.T) {
	var execs, requests atomic.Int32
	first := lostAnswerServer(t, &execs)
	second := answeringServer(t, &execs, &requests)
	p := failoverProvider(GatedHTTPClient(false, endpoint.NewRegistry(endpoint.Options{}), 2*time.Second), first.URL, second.URL)
	if _, status, err := p.tryDo(context.Background(), http.MethodGet, "/api2/json/version", nil); err != nil || status != http.StatusOK {
		t.Fatalf("GET = %d, %v; want 200 from the second endpoint", status, err)
	}
	if n := requests.Load(); n != 1 {
		t.Fatalf("the second endpoint got %d requests, want 1", n)
	}
}
