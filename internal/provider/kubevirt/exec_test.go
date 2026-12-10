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
	"crypto/sha1" //nolint:gosec // required by the WebSocket handshake (RFC 6455)
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// execFrames are stack frame prefixes that only an exec stream goroutine has.
var execFrames = []string{
	"k8s.io/client-go/tools/remotecommand.",
	"k8s.io/client-go/transport/websocket.",
	"github.com/gorilla/websocket.",
}

// execGoroutines returns the stacks of live goroutines that run exec code.
func execGoroutines() []string {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	var out []string
	for g := range strings.SplitSeq(string(buf), "\n\n") {
		for _, f := range execFrames {
			if strings.Contains(g, f) {
				out = append(out, g)
				break
			}
		}
	}
	return out
}

// execGoroutineGrace is how long an exec goroutine may outlive the exec
// call. client-go's WebSocket heartbeat goroutine notices a closed
// connection only at its next ping, which it sends every 5s.
const execGoroutineGrace = 7 * time.Second

// assertNoExecGoroutines fails if an exec goroutine is still alive after
// execGoroutineGrace.
func assertNoExecGoroutines(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(execGoroutineGrace)
	for {
		left := execGoroutines()
		if len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d exec goroutine(s) still alive:\n%s", len(left), strings.Join(left, "\n\n"))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func testClients(t *testing.T, host string, timeout time.Duration) Clients {
	t.Helper()
	cfg := &rest.Config{Host: host, TLSClientConfig: rest.TLSClientConfig{Insecure: true}}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("build clientset: %v", err)
	}
	return Clients{Clientset: cs, RestConfig: cfg, ExecTimeout: timeout}
}

// serverConns closes every hijacked connection when the test ends.
type serverConns struct {
	mu    sync.Mutex
	conns []net.Conn
}

func (s *serverConns) add(c net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conns = append(s.conns, c)
}

func (s *serverConns) closeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.conns {
		_ = c.Close()
	}
}

// upgradeServer completes the WebSocket handshake with the given subprotocol
// and then never sends or reads anything.
func upgradeServer(t *testing.T, subprotocol string) *httptest.Server {
	t.Helper()
	conns := &serverConns{}
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Sec-Websocket-Key")
		sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")) //nolint:gosec
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		conns.add(conn)
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n" +
			"Sec-WebSocket-Protocol: " + subprotocol + "\r\n\r\n")
		_ = rw.Flush()
	}))
	t.Cleanup(func() {
		conns.closeAll()
		ts.Close()
	})
	return ts
}

// should return within the exec timeout and leave no exec goroutine when the
// server accepts the connection but never answers the WebSocket handshake.
func TestExecInPod_RemoteHandshakeNeverAnswered(t *testing.T) {
	const timeout = 300 * time.Millisecond
	ts := hangingServer(t)
	p := New(testClients(t, ts.URL, timeout), "vm1", "ns")
	start := time.Now()
	_, _, err := p.execInPod(t.Context(), "ns", "virt-launcher-vm1", []string{"true"})
	if err == nil {
		t.Fatalf("execInPod returned nil error from a server that never answers")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("execInPod took %v, want it bounded by the %v exec timeout", elapsed, timeout)
	}
	assertNoExecGoroutines(t)
}

// should return within the exec timeout and leave no exec goroutine when the
// server completes the WebSocket upgrade and then stays silent.
func TestExecInPod_RemoteSilentAfterUpgrade(t *testing.T) {
	const timeout = 300 * time.Millisecond
	ts := upgradeServer(t, "v5.channel.k8s.io")
	p := New(testClients(t, ts.URL, timeout), "vm1", "ns")
	start := time.Now()
	_, _, err := p.execInPod(t.Context(), "ns", "virt-launcher-vm1", []string{"true"})
	if err == nil {
		t.Fatalf("execInPod returned nil error from a server that stays silent after the upgrade")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("execInPod took %v, want it bounded by the %v exec timeout", elapsed, timeout)
	}
	assertNoExecGoroutines(t)
}

// recordingServer answers every request with status and body, and records
// each request method.
func recordingServer(t *testing.T, status int, contentType, body string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var methods []string
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(ts.Close)
	return ts, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), methods...)
	}
}

// should send one WebSocket GET with no SPDY fallback, and name the minimum
// Kubernetes version when the server rejects the v5 protocol the way an older
// kubelet stream server does.
func TestExecInPod_UnsupportedProtocolNamesMinimumVersion(t *testing.T) {
	ts, methods := recordingServer(t, http.StatusBadRequest, "text/plain",
		"requested protocol(s) are not supported: [v5.channel.k8s.io]")
	p := New(testClients(t, ts.URL, 0), "vm1", "ns")
	_, _, err := p.execInPod(t.Context(), "ns", "virt-launcher-vm1", []string{"true"})
	if err == nil || !strings.Contains(err.Error(), "Kubernetes "+MinKubernetesVersion+" or later") {
		t.Fatalf("error = %v, want it to name Kubernetes %s or later", err, MinKubernetesVersion)
	}
	if got := methods(); len(got) != 1 || got[0] != http.MethodGet {
		t.Fatalf("requests = %v, want one GET (WebSocket only, no SPDY fallback)", got)
	}
}

// should name the minimum version when the server completes the handshake
// with an older subprotocol.
func TestExecInPod_OlderSubprotocolNamesMinimumVersion(t *testing.T) {
	ts := upgradeServer(t, "v4.channel.k8s.io")
	p := New(testClients(t, ts.URL, time.Second), "vm1", "ns")
	_, _, err := p.execInPod(t.Context(), "ns", "virt-launcher-vm1", []string{"true"})
	if err == nil || !strings.Contains(err.Error(), "Kubernetes "+MinKubernetesVersion+" or later") {
		t.Fatalf("error = %v, want it to name Kubernetes %s or later", err, MinKubernetesVersion)
	}
}

// should return an API status such as Forbidden as is, without the version
// hint, so an RBAC denial is not mistaken for an old cluster.
func TestExecInPod_ForbiddenKeepsStatus(t *testing.T) {
	ts, _ := recordingServer(t, http.StatusForbidden, "application/json",
		`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"pods \"virt-launcher-vm1\" is forbidden",`+
			`"reason":"Forbidden","code":403}`)
	p := New(testClients(t, ts.URL, 0), "vm1", "ns")
	_, _, err := p.execInPod(t.Context(), "ns", "virt-launcher-vm1", []string{"true"})
	if err == nil || !strings.Contains(err.Error(), "is forbidden") {
		t.Fatalf("error = %v, want the Forbidden status", err)
	}
	if strings.Contains(err.Error(), "or later") {
		t.Fatalf("error = %v, want no version hint for an API status", err)
	}
}

// should add the minimum-version hint only to the failure forms an older API
// server gives, and return every JSON status and proxy error as is.
func TestExecInPod_VersionHintOnlyForOlderServers(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		contentType string
		body        string
		wantHint    bool
	}{
		{name: "kubelet text 400 that parses as an empty status", status: http.StatusBadRequest,
			contentType: "text/plain", body: "requested protocol(s) are not supported: [v5.channel.k8s.io]", wantHint: true},
		{name: "kubelet text 400 with supported list", status: http.StatusBadRequest, contentType: "text/plain",
			body:     "requested protocol(s) are not supported: [v5.channel.k8s.io]; supports [v4.channel.k8s.io]\n",
			wantHint: true},
		{name: "empty 400", status: http.StatusBadRequest, contentType: "text/plain", wantHint: true},
		{name: "JSON 400 status", status: http.StatusBadRequest, contentType: "application/json",
			body: `{"kind":"Status","apiVersion":"v1","status":"Failure",` +
				`"message":"cannot exec into a container in a completed pod; current phase is Succeeded",` +
				`"reason":"BadRequest","code":400}`},
		{name: "plain 502", status: http.StatusBadGateway, contentType: "text/plain", body: "Bad Gateway"},
		{name: "HTML 502", status: http.StatusBadGateway, contentType: "text/html",
			body: "<html><body><h1>502 Bad Gateway</h1></body></html>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts, _ := recordingServer(t, tt.status, tt.contentType, tt.body)
			p := New(testClients(t, ts.URL, 0), "vm1", "ns")
			_, _, err := p.execInPod(t.Context(), "ns", "virt-launcher-vm1", []string{"true"})
			if err == nil {
				t.Fatalf("execInPod returned nil error")
			}
			if got := strings.Contains(err.Error(), "Kubernetes "+MinKubernetesVersion+" or later"); got != tt.wantHint {
				t.Fatalf("version hint = %v, want %v; error = %v", got, tt.wantHint, err)
			}
		})
	}
}

// wsBinaryFrame encodes payload as one unmasked server-to-client binary frame.
func wsBinaryFrame(payload []byte) []byte {
	n := len(payload)
	frame := make([]byte, 0, 10+n)
	switch {
	case n < 126:
		frame = append(frame, 0x82, byte(n))
	case n <= 0xFFFF:
		frame = append(frame, 0x82, 126, byte(n>>8), byte(n))
	default:
		frame = append(frame, 0x82, 127, 0, 0, 0, 0, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
	}
	return append(frame, payload...)
}

// floodingServer completes the v5 upgrade and then streams stdout frames
// until the client closes the connection.
func floodingServer(t *testing.T) *httptest.Server {
	t.Helper()
	conns := &serverConns{}
	chunk := append([]byte{1}, []byte(strings.Repeat("x", 32<<10))...) // channel 1 = stdout
	frame := wsBinaryFrame(chunk)
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Sec-Websocket-Key")
		sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")) //nolint:gosec
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		conns.add(conn)
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n" +
			"Sec-WebSocket-Protocol: v5.channel.k8s.io\r\n\r\n")
		if rw.Flush() != nil {
			return
		}
		for {
			if _, err := conn.Write(frame); err != nil {
				return
			}
		}
	}))
	t.Cleanup(func() {
		conns.closeAll()
		ts.Close()
	})
	return ts
}

// should stop an exec whose output passes ExecOutputLimit with a clear error,
// well before the exec timeout, and keep at most the limit in memory.
func TestExecInPod_OutputLimit(t *testing.T) {
	const limit = 256 << 10
	ts := floodingServer(t)
	clients := testClients(t, ts.URL, 10*time.Second)
	clients.ExecOutputLimit = limit
	p := New(clients, "vm1", "ns")
	start := time.Now()
	stdout, _, err := p.execInPod(t.Context(), "ns", "virt-launcher-vm1", []string{"true"})
	if err == nil || !errors.Is(err, errExecOutputTooLarge) || !strings.Contains(err.Error(), "stdout passed") {
		t.Fatalf("error = %v, want an output-too-large error for stdout", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("execInPod took %v, want it stopped at the limit, not at the 10s timeout", elapsed)
	}
	if len(stdout) > limit {
		t.Fatalf("kept %d bytes of stdout, want at most %d", len(stdout), limit)
	}
	assertNoExecGoroutines(t)
}

func TestRemoteClientCache_SetsExecOutputLimit(t *testing.T) {
	if got := NewRemoteClientCache(newRemoteTestScheme(t)).execOutputLimit; got != RemoteExecOutputLimit {
		t.Fatalf("execOutputLimit = %d, want %d", got, RemoteExecOutputLimit)
	}
}

func TestTruncateForError(t *testing.T) {
	short := strings.Repeat("e", maxErrorStderr)
	if got := truncateForError(short); got != short {
		t.Fatalf("truncateForError changed a %d-byte string", len(short))
	}
	long := strings.Repeat("e", 100000)
	got := truncateForError(long)
	if !strings.HasPrefix(got, short) || !strings.HasSuffix(got, "...(truncated, 100000 bytes total)") {
		t.Fatalf("truncateForError(100000 bytes) = %q..., want %d bytes and a truncation marker", got[:40], maxErrorStderr)
	}
	if len(got) > maxErrorStderr+64 {
		t.Fatalf("truncated length = %d, want about %d", len(got), maxErrorStderr)
	}
}
