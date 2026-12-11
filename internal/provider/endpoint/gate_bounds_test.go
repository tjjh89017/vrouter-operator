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

package endpoint

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
)

// isHeld reports whether the endpoint of rawURL is held, without taking a
// probe.
func isHeld(t *testing.T, r *Registry, rawURL string) bool {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.Begin(WithoutProbes(context.Background()), Key(u))
	return err != nil
}

// A server that reads the request and closes the connection without an
// answer is alive: the call fails with the error of the connection, and the
// endpoint is not held.
func TestConnectionClosedByTheServerIsNotHeld(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = http.ReadRequest(bufio.NewReader(c))
			_ = c.Close()
		}
	}()
	r := NewRegistry(Options{})
	u := "http://" + ln.Addr().String() + "/x"
	req, _ := http.NewRequest(http.MethodPost, u, strings.NewReader("{}"))
	_, err = gatedClient(r, 5*time.Second, nil).Do(req)
	if err == nil || errors.Is(err, ErrUnreachable) {
		t.Fatalf("closed connection: %v, want the connection error, not unreachable", err)
	}
	if isHeld(t, r, u) {
		t.Fatal("a server that closed the connection is held")
	}
}

// A caller whose deadline ends during the TLS handshake, before any
// connection is set up, learns nothing about the endpoint.
func TestCallerDeadlineBeforeAConnectionIsNotHeld(t *testing.T) {
	silent := newSilentListener(t)
	r := NewRegistry(Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err := get(ctx, gatedClient(r, 5*time.Second, nil), silent.url())
	if err == nil || errors.Is(err, ErrUnreachable) {
		t.Fatalf("caller deadline in the handshake: %v, want the deadline error", err)
	}
	if isHeld(t, r, silent.url()) {
		t.Fatal("the caller's own deadline held the endpoint")
	}
}

// A caller whose deadline ends while a protocol upgrade waits for its
// answer learns nothing about the endpoint.
func TestCallerDeadlineDuringAnUpgradeIsNotHeld(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		late := make(chan struct{})
		time.AfterFunc(time.Second, func() { close(late) })
		waitUntilGone(r, late)
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	r := NewRegistry(Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/exec", nil)
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	if _, err := gatedClient(r, 5*time.Second, nil).Do(req); err == nil || errors.Is(err, ErrUnreachable) {
		t.Fatalf("caller deadline in an upgrade: %v, want the deadline error", err)
	}
	if isHeld(t, r, srv.URL) {
		t.Fatal("the caller's own deadline held the endpoint")
	}
}

// Every request, the first one and a probe, to an address that accepts and
// never completes the TLS handshake ends at the connect bound of the
// registry, well before the request timeout. The cause says that no
// connection was made, and the endpoint stays held.
func TestConnectIsBounded(t *testing.T) {
	silent := newSilentListener(t)
	c := newClock()
	r := NewRegistry(Options{Now: c.Now, ConnectTimeout: 200 * time.Millisecond})
	for _, call := range []string{"first request", "probe"} {
		start := time.Now()
		err := get(context.Background(), gatedClient(r, 30*time.Second, nil), silent.url())
		took := time.Since(start)
		var unreachable *UnreachableError
		if !errors.As(err, &unreachable) || unreachable.Skipped() {
			t.Fatalf("%s: %v, want an unreachable error of a sent call", call, err)
		}
		var timeout *TimeoutError
		if !errors.As(err, &timeout) || !timeout.Connect {
			t.Fatalf("%s: %v, want the connect bound as its error", call, err)
		}
		if took < 200*time.Millisecond || took > 5*time.Second {
			t.Fatalf("%s took %v, want about the 200ms connect bound", call, took)
		}
		if unreachable.Cause != "no connection within 200ms" {
			t.Fatalf("%s: cause %q, want %q", call, unreachable.Cause, "no connection within 200ms")
		}
		if !isHeld(t, r, silent.url()) {
			t.Fatalf("the endpoint is not held after the %s", call)
		}
		c.Advance(HoldMax)
	}
}

// A request timeout shorter than the connect bound that ends a request
// before it connected gives the cause "no connection"; one that ends a
// request on a connection gives "no answer".
func TestTimeoutCauseTellsConnectionFromAnswer(t *testing.T) {
	silent := newSilentListener(t)
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		waitUntilGone(r, stop)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(stop) })
	for _, tc := range []struct{ url, cause string }{
		{silent.url(), "no connection within 400ms"},
		{srv.URL, "no answer within 400ms"},
	} {
		r := NewRegistry(Options{ConnectTimeout: 5 * time.Second})
		err := get(context.Background(), gatedClient(r, 400*time.Millisecond, nil), tc.url)
		var u *UnreachableError
		if !errors.As(err, &u) || u.Cause != tc.cause {
			t.Fatalf("request to %s: %v, want an unreachable error with cause %q", tc.url, err, tc.cause)
		}
	}
}

// logLines returns a context whose logger appends each line to lines.
func logLines(lines *[]string) context.Context {
	var mu sync.Mutex
	log := funcr.New(func(prefix, args string) {
		mu.Lock()
		defer mu.Unlock()
		*lines = append(*lines, args)
	}, funcr.Options{})
	return logr.NewContext(context.Background(), log)
}

// The log line of a newly held endpoint names the stage that the connection
// set-up of the failed request reached, with its time. The error and its
// cause do not carry it, so the status message of a config stays the same
// for the whole outage.
func TestUnreachableLogNamesTheStage(t *testing.T) {
	silent := newSilentListener(t)
	refused, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refusedURL := "http://" + refused.Addr().String()
	_ = refused.Close()
	for _, tc := range []struct {
		url       string
		want, not []string
	}{
		{silent.url(), []string{`"stage"="connect done after `, ", TLS started after "}, []string{"TLS done"}},
		{refusedURL, []string{`"stage"="connect done failed after `}, []string{"TLS"}},
	} {
		var lines []string
		r := NewRegistry(Options{ConnectTimeout: 200 * time.Millisecond})
		err := get(logLines(&lines), gatedClient(r, 30*time.Second, nil), tc.url)
		if !errors.Is(err, ErrUnreachable) {
			t.Fatalf("request to %s: %v, want unreachable", tc.url, err)
		}
		if strings.Contains(err.Error(), "after ") {
			t.Fatalf("the error carries the stage: %v", err)
		}
		var held string
		for _, l := range lines {
			if strings.Contains(l, "endpoint unreachable") {
				held = l
			}
		}
		for _, w := range tc.want {
			if !strings.Contains(held, w) {
				t.Fatalf("log line %q of %s, want %q in it", held, tc.url, w)
			}
		}
		for _, n := range tc.not {
			if strings.Contains(held, n) {
				t.Fatalf("log line %q of %s, want no %q in it", held, tc.url, n)
			}
		}
	}
}

// A server that accepts the TCP connection and resets it at once is held
// over https, where the reset ends the TLS handshake before a connection
// exists, with the cause "connection reset". Over plain http the request
// was sent on a connection: the endpoint is alive and is not held.
func TestAcceptAndResetCause(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if tc, ok := c.(*net.TCPConn); ok {
				_ = tc.SetLinger(0)
			}
			_, _ = c.Read(make([]byte, 1))
			_ = c.Close()
		}
	}()
	r := NewRegistry(Options{})
	err = get(context.Background(), gatedClient(r, 2*time.Second, nil), "https://"+ln.Addr().String()+"/x")
	var u *UnreachableError
	if !errors.As(err, &u) || u.Cause != "connection reset" {
		t.Fatalf("https: %v, want an unreachable error with cause %q", err, "connection reset")
	}
	plain := "http://" + ln.Addr().String() + "/x"
	if err := get(context.Background(), gatedClient(r, 2*time.Second, nil), plain); err == nil || errors.Is(err, ErrUnreachable) {
		t.Fatalf("http: %v, want the reset error, not unreachable", err)
	}
	if isHeld(t, r, plain) {
		t.Fatal("http: a server that resets a sent request is held")
	}
}

// readAll reads the body of a GET to u through a gated client.
func readAll(t *testing.T, r *Registry, timeout time.Duration, u string) ([]byte, time.Duration, error) {
	t.Helper()
	start := time.Now()
	resp, err := gatedClient(r, timeout, nil).Get(u)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return body, time.Since(start), err
}

// The request timeout bounds the whole request, the body too, from its start
// to the close of the body; it must not end the read of a body that the
// server sends in time.
func TestBodyIsReadWithinTheTimeout(t *testing.T) {
	large := bytes.Repeat([]byte("0123456789abcdef"), 1<<19) // 8 MiB, more than the socket buffers
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/large" {
			_, _ = w.Write(large)
			return
		}
		for range 10 {
			_, _ = w.Write([]byte("0123456789"))
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond)
		}
	}))
	t.Cleanup(srv.Close)
	r := NewRegistry(Options{})

	body, _, err := readAll(t, r, 5*time.Second, srv.URL+"/large")
	if err != nil || !bytes.Equal(body, large) {
		t.Fatalf("large body: %d of %d bytes, error %v", len(body), len(large), err)
	}
	body, took, err := readAll(t, r, 3*time.Second, srv.URL+"/slow")
	if err != nil || len(body) != 100 {
		t.Fatalf("slow body: %d of 100 bytes after %v, error %v", len(body), took, err)
	}
}

// A body that never ends fails at the request timeout. The endpoint
// answered with its headers, so the outcome is Reached and the endpoint is
// not held.
func TestBodyThatNeverEndsFailsAtTheTimeout(t *testing.T) {
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		waitUntilGone(r, stop)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(stop) })
	r := NewRegistry(Options{})
	body, took, err := readAll(t, r, 500*time.Millisecond, srv.URL)
	if err == nil {
		t.Fatalf("read of a body that never ends: %q and no error", body)
	}
	if took < 500*time.Millisecond || took > 5*time.Second {
		t.Fatalf("read failed after %v, want at the 500ms timeout", took)
	}
	if errors.Is(err, ErrUnreachable) || isHeld(t, r, srv.URL) {
		t.Fatalf("read error %v; the endpoint answered and must not be held", err)
	}
}

func TestDescribeCause(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&TimeoutError{After: 30 * time.Second, Err: context.DeadlineExceeded}, "no answer within 30s"},
		{&TimeoutError{Connect: true, After: 10 * time.Second}, "no connection within 10s"},
		{&net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", Name: "pve9.example", IsNotFound: true}}, "no such host"},
		{&net.DNSError{Err: "server misbehaving", Name: "pve9.example"}, "name lookup failed"},
		{errors.New(`Get "https://10.0.0.1:8006/api2/json": net/http: TLS handshake timeout`), "TLS handshake timeout"},
		{errors.New(`rpc error: code = Unavailable desc = connection error: desc = "transport: Error while dialing: dial tcp 10.0.0.9:50051: connect: connection refused"`), "connection refused"},
		{errors.New("dial tcp 10.0.0.1:8006: i/o timeout"), "connection timed out"},
		{&net.OpError{Op: "read", Err: os.NewSyscallError("read", syscall.ECONNRESET)}, "connection reset"},
		{errors.New("read tcp 10.0.0.2:1->10.0.0.1:8006: read: connection reset by peer"), "connection reset"},
		{errors.New("something else at 10.0.0.1"), "no answer"},
	} {
		if got := describeCause(tc.err); got != tc.want {
			t.Errorf("describeCause(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

// The cause in the error of a refused endpoint is the stable text, and the
// address is not part of it.
func TestRefusedEndpointCause(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	r := NewRegistry(Options{})
	err = get(context.Background(), gatedClient(r, time.Second, nil), "http://"+addr+"/")
	var u *UnreachableError
	if !errors.As(err, &u) || u.Cause != "connection refused" {
		t.Fatalf("refused request: %v, want cause %q", err, "connection refused")
	}
}
