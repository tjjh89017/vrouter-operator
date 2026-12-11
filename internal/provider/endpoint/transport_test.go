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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"k8s.io/streaming/pkg/httpstream"
)

// silentListener accepts TCP connections on 127.0.0.1 and never writes. It
// counts the connections it accepted.
type silentListener struct {
	ln       net.Listener
	accepted atomic.Int32
	mu       sync.Mutex
	conns    []net.Conn
}

func newSilentListener(t *testing.T) *silentListener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &silentListener{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.accepted.Add(1)
			s.mu.Lock()
			s.conns = append(s.conns, c)
			s.mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, c := range s.conns {
			_ = c.Close()
		}
	})
	return s
}

func (s *silentListener) url() string { return "https://" + s.ln.Addr().String() }

// gatedClient returns a client like the Proxmox one: a request timeout, and
// the gate of r between the client and the transport.
func gatedClient(r *Registry, timeout time.Duration, base *http.Transport) *http.Client {
	if base == nil {
		base = http.DefaultTransport.(*http.Transport).Clone()
	}
	return &http.Client{Transport: r.WrapTransport(base, timeout)}
}

func get(ctx context.Context, c *http.Client, u string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

func TestSilentEndpointIsHeldAndNotDialedAgain(t *testing.T) {
	silent := newSilentListener(t)
	r := NewRegistry(Options{})
	c := gatedClient(r, 300*time.Millisecond, nil)

	err := get(context.Background(), c, silent.url()+"/api2/json/version")
	if !errors.Is(err, ErrUnreachable) {
		t.Fatalf("first request: %v, want an unreachable error", err)
	}
	start := time.Now()
	err = get(context.Background(), c, silent.url()+"/api2/json/cluster/resources")
	if !errors.Is(err, ErrUnreachable) {
		t.Fatalf("second request: %v, want an unreachable error", err)
	}
	if took := time.Since(start); took > 50*time.Millisecond {
		t.Fatalf("held request took %v, want it to fail at once", took)
	}
	if n := silent.accepted.Load(); n != 1 {
		t.Fatalf("the silent endpoint accepted %d connections, want 1: the held request must not dial", n)
	}
}

func TestRefusedEndpointIsHeld(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	r := NewRegistry(Options{})
	c := gatedClient(r, time.Second, nil)
	if err := get(context.Background(), c, "http://"+addr+"/"); !errors.Is(err, ErrUnreachable) ||
		!strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("refused request: %v, want an unreachable error that keeps the cause", err)
	}
	if _, err := r.Begin(context.Background(), "http://"+addr); err == nil {
		t.Fatal("a refused endpoint is not held")
	}
}

func TestAnswersAreNotHeld(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "authentication failure", http.StatusUnauthorized)
	}))
	defer srv.Close()
	r := NewRegistry(Options{})

	t.Run("an HTTP error status", func(t *testing.T) {
		base := srv.Client().Transport.(*http.Transport).Clone()
		c := gatedClient(r, time.Second, base)
		req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status %d, want 401", resp.StatusCode)
		}
	})
	t.Run("a certificate that is not trusted", func(t *testing.T) {
		c := gatedClient(r, time.Second, nil)
		err := get(context.Background(), c, srv.URL)
		if err == nil || errors.Is(err, ErrUnreachable) || !strings.Contains(err.Error(), "certificate") {
			t.Fatalf("TLS failure: %v, want the certificate error unchanged", err)
		}
	})
	u, _ := url.Parse(srv.URL)
	if _, err := r.Begin(context.Background(), Key(u)); err != nil {
		t.Fatalf("an endpoint that answered is held: %v", err)
	}
}

func TestCallerDeadlineOnAnOpenConnectionIsNotAFailure(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		waitUntilGone(r, release)
	}))
	defer srv.Close()
	defer close(release)
	r := NewRegistry(Options{})
	c := gatedClient(r, 5*time.Second, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err := get(ctx, c, srv.URL)
	if err == nil || errors.Is(err, ErrUnreachable) {
		t.Fatalf("slow answer cut by the caller: %v, want the deadline error, not unreachable", err)
	}
	u, _ := url.Parse(srv.URL)
	if _, err := r.Begin(context.Background(), Key(u)); err != nil {
		t.Fatalf("a slow endpoint is held after the caller's deadline: %v", err)
	}
}

func TestRequestThatWaitsItsFullTimeoutIsAFailure(t *testing.T) {
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		waitUntilGone(r, stop)
	}))
	defer srv.Close()
	defer close(stop)
	r := NewRegistry(Options{})
	c := gatedClient(r, 300*time.Millisecond, nil)
	if err := get(context.Background(), c, srv.URL); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("request that got no answer within its timeout: %v, want unreachable", err)
	}
}

func TestCanceledRequestIsUnknown(t *testing.T) {
	silent := newSilentListener(t)
	r := NewRegistry(Options{})
	c := gatedClient(r, 5*time.Second, nil)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	if err := get(ctx, c, silent.url()); err == nil || errors.Is(err, ErrUnreachable) {
		t.Fatalf("canceled request: %v, want the cancel error", err)
	}
	if _, err := r.Begin(context.Background(), Key(&url.URL{Scheme: "https", Host: silent.ln.Addr().String()})); err != nil {
		t.Fatalf("a canceled request held the endpoint: %v", err)
	}
}

// deadlinePassed is a context whose deadline has passed and which does not
// report its end yet, as a context does for a moment after its deadline.
type deadlinePassed struct{ context.Context }

func (deadlinePassed) Deadline() (time.Time, bool) { return time.Now().Add(-time.Millisecond), true }
func (deadlinePassed) Err() error                  { return nil }
func (deadlinePassed) Done() <-chan struct{}       { return nil }
func (deadlinePassed) Value(any) any               { return nil }

func TestHTTPOutcome(t *testing.T) {
	bg := context.Background()
	canceled, cancel := context.WithCancel(bg)
	cancel()
	expired, cancelExpired := context.WithDeadline(bg, time.Now().Add(-time.Second))
	defer cancelExpired()
	timeout := fmt.Errorf("get: %w", context.DeadlineExceeded)
	cases := []struct {
		name string
		ctx  context.Context
		res  RequestResult
		want Outcome
	}{
		{"response", bg, RequestResult{}, Reached},
		{"refused upgrade", bg, RequestResult{Err: &httpstream.UpgradeFailureError{Cause: errors.New("403")}, Upgrade: true}, Reached},
		{"canceled by the caller", canceled, RequestResult{Err: context.Canceled}, Unknown},
		{"no connection", bg, RequestResult{Err: errors.New("connection refused")}, Failed},
		{"upgrade without answer", bg, RequestResult{Err: timeout, Upgrade: true, Connected: true}, Failed},
		{"full timeout on a connection", bg, RequestResult{Err: timeout, Connected: true, Elapsed: 30 * time.Second, Timeout: 30 * time.Second}, Failed},
		{"caller deadline on a connection", expired, RequestResult{Err: timeout, Connected: true, Elapsed: 10 * time.Second, Timeout: 30 * time.Second}, Unknown},
		{"caller deadline before a connection", expired, RequestResult{Err: timeout}, Unknown},
		{"caller deadline during an upgrade", expired, RequestResult{Err: timeout, Upgrade: true, Connected: true, Elapsed: time.Second, Timeout: 30 * time.Second}, Unknown},
		{"exec deadline at the full timeout of a connected upgrade", expired, RequestResult{Err: timeout, Upgrade: true, Connected: true, Elapsed: 30 * time.Second, Timeout: 30 * time.Second}, Unknown},
		{"exec deadline after 29.5s of a connected upgrade", expired, RequestResult{Err: timeout, Upgrade: true, Connected: true, Elapsed: 29500 * time.Millisecond, Timeout: 30 * time.Second}, Unknown},
		{"exec deadline at the full timeout of an upgrade without a connection", expired, RequestResult{Err: timeout, Upgrade: true, Elapsed: 30 * time.Second, Timeout: 30 * time.Second}, Failed},
		{"caller deadline after 10s without a connection", expired, RequestResult{Err: timeout, Elapsed: 10 * time.Second, Timeout: 30 * time.Second}, Unknown},
		{"i/o timeout at the caller deadline before the context reports it", deadlinePassed{}, RequestResult{Err: fmt.Errorf("read: %w", os.ErrDeadlineExceeded), Upgrade: true, Connected: true, Elapsed: 300 * time.Millisecond, Timeout: 30 * time.Second}, Unknown},
		{"canceled at the full timeout without a connection", canceled, RequestResult{Err: context.Canceled, Elapsed: 30 * time.Second, Timeout: 30 * time.Second}, Unknown},
		{"canceled at the full timeout", canceled, RequestResult{Err: context.Canceled, Connected: true, Elapsed: 30 * time.Second, Timeout: 30 * time.Second}, Unknown},
		{"reset on a connection", bg, RequestResult{Err: fmt.Errorf("read: %w", syscall.ECONNRESET), Connected: true}, Unknown},
		{"closed on a connection", bg, RequestResult{Err: fmt.Errorf("post: %w", io.EOF), Connected: true}, Unknown},
		{"server closed an idle kept-alive connection", bg, RequestResult{Err: fmt.Errorf("Post \"http://pve1:8006/x\": %w", errors.New("http: server closed idle connection")), Connected: true}, Unknown},
		{"reset before a connection", bg, RequestResult{Err: fmt.Errorf("dial: %w", syscall.ECONNRESET)}, Failed},
		{"other error on a connection", bg, RequestResult{Err: errors.New("malformed HTTP response"), Connected: true}, Failed},
	}
	for _, tc := range cases {
		if got := HTTPOutcome(tc.ctx, tc.res); got != tc.want {
			t.Errorf("%s: HTTPOutcome() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestKey(t *testing.T) {
	for in, want := range map[string]string{
		"https://PVE1.example.com:8006/api2/json": "https://pve1.example.com:8006",
		"https://api.example.com":                 "https://api.example.com:443",
		"http://10.0.0.1/":                        "http://10.0.0.1:80",
		"wss://api.example.com:6443/exec":         "https://api.example.com:6443",
		"https://[fd00::1]:6443":                  "https://[fd00::1]:6443",
	} {
		u, err := url.Parse(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := Key(u); got != want {
			t.Errorf("Key(%q) = %q, want %q", in, got, want)
		}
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
