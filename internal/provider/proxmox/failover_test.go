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
	"sync"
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
			pid, err := p.agentExec(context.Background(), testNode, sendOnce, []string{"/bin/vbash", "/root/x.sh"})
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

// should not send the file write of the apply script to the next endpoint
// after the first one got it and lost the answer.
func TestTryDo_FileWriteThatReachedAnEndpointIsNotSentAgain(t *testing.T) {
	var execs, requests atomic.Int32
	first := lostAnswerServer(t, &execs)
	second := answeringServer(t, &execs, &requests)
	p := failoverProvider(GatedHTTPClient(false, endpoint.NewRegistry(endpoint.Options{}), 2*time.Second), first.URL, second.URL)
	if err := p.agentFileWrite(context.Background(), testNode, []byte(`{"file":"/x","content":"y"}`)); err == nil {
		t.Fatal("agentFileWrite() = nil, want the error of the lost answer")
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("the second endpoint got %d requests, want 0", n)
	}
}

// should send a request that is safe to repeat to the next endpoint after the
// first one lost the answer: the agent ping of a readiness check and its
// read-only command must not fail while a second endpoint answers.
func TestTryDo_SafeRequestFailsOverAfterALostAnswer(t *testing.T) {
	var execs, requests atomic.Int32
	first := lostAnswerServer(t, &execs)
	second := answeringServer(t, &execs, &requests)
	reg := endpoint.NewRegistry(endpoint.Options{})
	p := failoverProvider(GatedHTTPClient(false, reg, 2*time.Second), first.URL, second.URL)
	if err := p.agentPing(context.Background(), testNode); err != nil {
		t.Fatalf("agentPing() = %v, want the answer of the second endpoint", err)
	}
	if n := requests.Load(); n != 1 {
		t.Fatalf("the second endpoint got %d requests, want 1", n)
	}
	pid, err := p.agentExec(context.Background(), testNode, safeToRepeat, []string{"/usr/bin/systemctl", "show"})
	if err != nil || pid != 4242 {
		t.Fatalf("read-only agentExec() = %d, %v; want 4242 from the second endpoint", pid, err)
	}
	if reg.Check(first.URL) != nil {
		t.Fatal("the endpoint that closed the connection is held")
	}
}

// keepAliveServer answers the first request of each connection and closes
// the connection without an answer on the second one, like a server that
// closed a kept-alive connection just as the client sent on it. It fails the
// test when a request carries an Idempotency-Key header.
func keepAliveServer(t *testing.T, requests *atomic.Int32) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	seen := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		requests.Add(1)
		if _, ok := r.Header["Idempotency-Key"]; ok {
			t.Errorf("the request carries an Idempotency-Key header")
		}
		mu.Lock()
		seen[r.RemoteAddr]++
		n := seen[r.RemoteAddr]
		mu.Unlock()
		if n == 1 {
			_, _ = w.Write([]byte(`{"data":null}`))
			return
		}
		if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = c.Close()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// should send a request that is safe to repeat again on a new connection to
// the same endpoint when the server closed the kept-alive connection it was
// sent on; a sendOnce request is not sent again.
func TestTryDo_ClosedKeepAliveIsRetriedForSafeRequestsOnly(t *testing.T) {
	for _, tc := range []struct {
		rule     sendRule
		wantErr  bool
		requests int32
	}{
		{safeToRepeat, false, 3},
		{sendOnce, true, 2},
	} {
		var requests, execs, other atomic.Int32
		srv := keepAliveServer(t, &requests)
		second := answeringServer(t, &execs, &other)
		p := failoverProvider(GatedHTTPClient(false, endpoint.NewRegistry(endpoint.Options{}), 2*time.Second), srv.URL, second.URL)
		path := "/api2/json/nodes/" + testNode + "/qemu/100/agent/ping"
		if _, err := p.post(context.Background(), path, nil, tc.rule); err != nil {
			t.Fatalf("rule %d, first POST: %v", tc.rule, err)
		}
		_, err := p.post(context.Background(), path, nil, tc.rule)
		if (err != nil) != tc.wantErr {
			t.Fatalf("rule %d, POST on the closed kept-alive connection: %v, want error %v", tc.rule, err, tc.wantErr)
		}
		if n := requests.Load(); n != tc.requests {
			t.Fatalf("rule %d: the endpoint got %d requests, want %d", tc.rule, n, tc.requests)
		}
		if n := other.Load(); n != 0 {
			t.Fatalf("rule %d: the second endpoint got %d requests, want 0", tc.rule, n)
		}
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
	pid, err := p.agentExec(context.Background(), testNode, sendOnce, []string{"/bin/vbash", "/root/x.sh"})
	if err != nil || pid != 4242 || execs.Load() != 1 {
		t.Fatalf("agentExec() = %d, %v with %d execs; want 4242, nil, 1", pid, err, execs.Load())
	}
	// The refused endpoint is now held; the next POST skips it without a
	// connection and goes to the second endpoint as well.
	if _, err := p.agentExec(context.Background(), testNode, sendOnce, []string{"/bin/true"}); err != nil || execs.Load() != 2 {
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
	if a, err := p.tryDo(context.Background(), http.MethodGet, "/api2/json/version", nil, safeToRepeat); err != nil || a.status != http.StatusOK {
		t.Fatalf("GET = %d, %v; want 200 from the second endpoint", a.status, err)
	}
	if n := requests.Load(); n != 1 {
		t.Fatalf("the second endpoint got %d requests, want 1", n)
	}
}

// guestServer is a Proxmox API of one guest. Its agent exec of a command
// that removes files answers with a pid; every other agent exec, the ping
// and the file write lose their answer when lose is set, and otherwise
// answer. A command that ran is counted in starts unless it removes files.
// exec-status reports an exit with code 0 and the output "exited". wrap,
// when set, wraps the handler.
func guestServer(t *testing.T, lose bool, starts *atomic.Int32, wrap func(http.Handler) http.Handler) *httptest.Server {
	t.Helper()
	var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		isExec := strings.HasSuffix(r.URL.Path, "/agent/exec")
		removes := isExec && strings.Contains(string(body), `"/bin/rm"`)
		if isExec && !removes {
			starts.Add(1)
		}
		if lose && !removes && r.Method == http.MethodPost {
			if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = c.Close()
			}
			return
		}
		switch {
		case isExec && strings.Contains(string(body), "/etc/os-release"):
			_, _ = w.Write([]byte(`{"data":{"pid":4241}}`))
		case isExec:
			_, _ = w.Write([]byte(`{"data":{"pid":4242}}`))
		case strings.HasSuffix(r.URL.Path, "/agent/exec-status") && r.URL.Query().Get("pid") == "4241":
			_, _ = w.Write([]byte(`{"data":{"exited":1,"exitcode":0,"out-data":"ID=vyos\n"}}`))
		case strings.HasSuffix(r.URL.Path, "/agent/exec-status"):
			_, _ = w.Write([]byte(`{"data":{"exited":1,"exitcode":0,"out-data":"exited\n"}}`))
		default:
			_, _ = w.Write([]byte(`{"data":null}`))
		}
	})
	if wrap != nil {
		h = wrap(h)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// should pass the readiness check through the second endpoint when the
// first one loses the answers of the agent ping and of the read-only
// command: both may run again.
func TestCheckReady_FailsOverAfterALostAnswer(t *testing.T) {
	var lostStarts, starts atomic.Int32
	first := guestServer(t, true, &lostStarts, nil)
	second := guestServer(t, false, &starts, nil)
	p := failoverProvider(GatedHTTPClient(false, endpoint.NewRegistry(endpoint.Options{}), 2*time.Second), first.URL, second.URL)
	if err := p.CheckReady(context.Background()); err != nil {
		t.Fatalf("CheckReady() = %v, want the answers of the second endpoint", err)
	}
	if n := starts.Load(); n != 2 {
		t.Fatalf("the second endpoint ran %d commands, want the two read-only commands", n)
	}
}

// should start the apply script, in one call or from parts, on one endpoint
// only: a start whose answer was lost returns an error and is not sent to
// the next endpoint, which reaches the same guest.
func TestExecScript_StartIsSentToOneEndpointOnly(t *testing.T) {
	for name, config := range map[string]string{
		"one call": "interfaces {}",
		"parts":    strings.Repeat("a", maxFileWriteContent+1),
	} {
		t.Run(name, func(t *testing.T) {
			var lostStarts, starts atomic.Int32
			// The first endpoint answers the file writes and loses the
			// answer of the start.
			first := guestServer(t, false, &lostStarts, startLostHandler)
			second := guestServer(t, false, &starts, nil)
			p := failoverProvider(GatedHTTPClient(false, endpoint.NewRegistry(endpoint.Options{}), 2*time.Second), first.URL, second.URL)
			if _, err := p.ExecScript(context.Background(), config, "", false); err == nil {
				t.Fatal("ExecScript() = nil, want the error of the lost answer")
			}
			if n := lostStarts.Load(); n != 1 {
				t.Fatalf("the first endpoint got %d starts, want 1", n)
			}
			if n := starts.Load(); n != 0 {
				t.Fatalf("the second endpoint got %d starts, want 0", n)
			}
		})
	}
}

// startLostHandler passes every request to next, except an agent exec that
// does not remove files: next sees it and counts it, and its answer is lost.
func startLostHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		if !strings.HasSuffix(r.URL.Path, "/agent/exec") || strings.Contains(string(body), `"/bin/rm"`) {
			next.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(httptest.NewRecorder(), r)
		if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = c.Close()
		}
	})
}
