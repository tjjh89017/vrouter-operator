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

package daemon

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	controlpb "github.com/tjjh89017/vrouter-daemon/gen/go/controlpb"
	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider/endpoint"
)

// isConnectedServer is a ControlService on 127.0.0.1 whose IsConnected
// answers with answer, or never answers when answer is nil.
type isConnectedServer struct {
	controlpb.UnimplementedControlServiceServer
	answer func() (*controlpb.IsConnectedResponse, error)
	calls  atomic.Int32
}

func (s *isConnectedServer) IsConnected(ctx context.Context, _ *controlpb.IsConnectedRequest) (*controlpb.IsConnectedResponse, error) {
	s.calls.Add(1)
	if s.answer == nil {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.answer()
}

func serveControl(t *testing.T, s *isConnectedServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	controlpb.RegisterControlServiceServer(srv, s)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

func gatedDaemon(t *testing.T, addr string, r *endpoint.Registry) *Provider {
	t.Helper()
	p, err := New(&vrouterv1.DaemonConfig{Address: addr, AgentID: "agent-1"}, r)
	if err != nil {
		t.Fatal(err)
	}
	// The connection pool is per address and lives as long as the process.
	// A later test can get the same port; it must not get a connection to
	// the server of this test.
	t.Cleanup(func() {
		connMu.Lock()
		defer connMu.Unlock()
		if conn, ok := connMap[addr]; ok {
			_ = conn.Close()
			delete(connMap, addr)
		}
	})
	p.connectedTimeout = 300 * time.Millisecond
	return p
}

// should bound an IsConnected call that the daemon never answers, hold the
// address, and fail the next call at once without sending it.
func TestIsVMRunning_HungDaemonIsHeld(t *testing.T) {
	s := &isConnectedServer{}
	r := endpoint.NewRegistry(endpoint.Options{})
	p := gatedDaemon(t, serveControl(t, s), r)

	start := time.Now()
	_, err := p.IsVMRunning(context.Background())
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("IsVMRunning took %v, want it bounded by the IsConnected timeout", took)
	}
	var u *endpoint.UnreachableError
	if !errors.As(err, &u) || !strings.HasPrefix(u.Endpoint, "grpc://127.0.0.1:") {
		t.Fatalf("IsVMRunning() error = %v, want an *UnreachableError for the daemon address", err)
	}
	start = time.Now()
	if _, err := p.IsVMRunning(context.Background()); !errors.Is(err, endpoint.ErrUnreachable) {
		t.Fatalf("second IsVMRunning() error = %v, want unreachable", err)
	}
	if took := time.Since(start); took > 50*time.Millisecond {
		t.Fatalf("held call took %v, want it at once", took)
	}
	if n := s.calls.Load(); n != 1 {
		t.Fatalf("the daemon got %d IsConnected calls, want 1", n)
	}
}

// should hold an address that refuses connections.
func TestIsVMRunning_RefusedDaemonIsHeld(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()
	p := gatedDaemon(t, addr, endpoint.NewRegistry(endpoint.Options{}))
	if _, err := p.IsVMRunning(context.Background()); !errors.Is(err, endpoint.ErrUnreachable) {
		t.Fatalf("IsVMRunning() error = %v, want unreachable", err)
	}
}

// should keep an error status that the daemon answered, and not hold the
// address: the daemon answers.
func TestIsVMRunning_AnsweredErrorIsNotHeld(t *testing.T) {
	var mu sync.Mutex
	code := codes.Internal
	s := &isConnectedServer{answer: func() (*controlpb.IsConnectedResponse, error) {
		mu.Lock()
		defer mu.Unlock()
		if code == codes.OK {
			return &controlpb.IsConnectedResponse{Connected: true}, nil
		}
		return nil, status.Error(code, "redis is down")
	}}
	p := gatedDaemon(t, serveControl(t, s), endpoint.NewRegistry(endpoint.Options{}))
	for range 2 {
		_, err := p.IsVMRunning(context.Background())
		if err == nil || errors.Is(err, endpoint.ErrUnreachable) || status.Code(errors.Unwrap(err)) != codes.Internal {
			t.Fatalf("IsVMRunning() error = %v, want the Internal status unchanged", err)
		}
	}
	mu.Lock()
	code = codes.OK
	mu.Unlock()
	if running, err := p.IsVMRunning(context.Background()); err != nil || !running {
		t.Fatalf("IsVMRunning() = %v, %v; want true", running, err)
	}
}

// should not hold the address when the caller cancels the call.
func TestIsVMRunning_CanceledCallIsNotHeld(t *testing.T) {
	s := &isConnectedServer{}
	r := endpoint.NewRegistry(endpoint.Options{})
	p := gatedDaemon(t, serveControl(t, s), r)
	p.connectedTimeout = 5 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	if _, err := p.IsVMRunning(ctx); err == nil || errors.Is(err, endpoint.ErrUnreachable) {
		t.Fatalf("IsVMRunning() error = %v, want the cancel error", err)
	}
	if _, err := r.Begin(context.Background(), p.endpointKey); err != nil {
		t.Fatalf("a canceled call held the address: %v", err)
	}
}

// should not hold the address when a shorter deadline of the caller ends
// the call: the daemon may only be slow.
func TestIsVMRunning_CallerDeadlineIsNotHeld(t *testing.T) {
	s := &isConnectedServer{}
	r := endpoint.NewRegistry(endpoint.Options{})
	p := gatedDaemon(t, serveControl(t, s), r)
	p.connectedTimeout = 5 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := p.IsVMRunning(ctx); err == nil || errors.Is(err, endpoint.ErrUnreachable) {
		t.Fatalf("IsVMRunning() error = %v, want the deadline error", err)
	}
	if _, err := r.Begin(context.Background(), p.endpointKey); err != nil {
		t.Fatalf("the caller's deadline held the address: %v", err)
	}
}

// should not hold the address when the server ends the call at the caller's
// shorter deadline before the caller's context reports it. The server stands
// in for that race: it answers DeadlineExceeded at once to a call that
// carries a deadline.
func TestIsVMRunning_ServerEndsAtTheCallerDeadlineIsNotHeld(t *testing.T) {
	var sawDeadline atomic.Bool
	s := &isConnectedServer{}
	s.answer = func() (*controlpb.IsConnectedResponse, error) {
		sawDeadline.Store(true)
		return nil, status.Error(codes.DeadlineExceeded, "context deadline exceeded")
	}
	r := endpoint.NewRegistry(endpoint.Options{})
	p := gatedDaemon(t, serveControl(t, s), r)
	p.connectedTimeout = 5 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := p.IsVMRunning(ctx)
	if !sawDeadline.Load() || status.Code(errors.Unwrap(err)) != codes.DeadlineExceeded {
		t.Fatalf("IsVMRunning() error = %v, want the DeadlineExceeded status of the server", err)
	}
	if ctx.Err() != nil {
		t.Fatal("the caller's context ended; the test needs the server to end the call first")
	}
	if _, err := r.Begin(context.Background(), p.endpointKey); err != nil {
		t.Fatalf("the caller's deadline held the address: %v", err)
	}
}

// should name the cause of the outage in the error: a stable text without
// the address.
func TestIsVMRunning_CauseOfTheOutage(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()
	_, err = gatedDaemon(t, addr, endpoint.NewRegistry(endpoint.Options{})).IsVMRunning(context.Background())
	var u *endpoint.UnreachableError
	if !errors.As(err, &u) || u.Cause != "connection refused" {
		t.Fatalf("refused: %v, want cause %q", err, "connection refused")
	}

	_, err = gatedDaemon(t, serveControl(t, &isConnectedServer{}), endpoint.NewRegistry(endpoint.Options{})).
		IsVMRunning(context.Background())
	if !errors.As(err, &u) || u.Cause != "no answer within 300ms" {
		t.Fatalf("hung: %v, want cause %q", err, "no answer within 300ms")
	}
}

// should not hold an address whose server accepts the connection and closes
// it: the address is alive, and the call cost no wait.
func TestIsVMRunning_ClosedConnectionIsNotHeld(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lis.Close() })
	go func() {
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	r := endpoint.NewRegistry(endpoint.Options{})
	p := gatedDaemon(t, lis.Addr().String(), r)
	p.connectedTimeout = 2 * time.Second
	_, err = p.IsVMRunning(context.Background())
	if err == nil || errors.Is(err, endpoint.ErrUnreachable) {
		t.Fatalf("IsVMRunning() error = %v, want the connection error, not unreachable", err)
	}
	if _, err := r.Begin(endpoint.WithoutProbes(context.Background()), p.endpointKey); err != nil {
		t.Fatalf("a closed connection held the address: %v", err)
	}
}

// should not probe a held address when built without probes: after the
// hold the call still fails at once and sends nothing, until a provider that
// probes gets an answer.
func TestIsVMRunning_WithoutProbesWaitsForAProbe(t *testing.T) {
	var mu sync.Mutex
	silent := true
	s := &isConnectedServer{}
	s.answer = func() (*controlpb.IsConnectedResponse, error) {
		mu.Lock()
		defer mu.Unlock()
		if silent {
			time.Sleep(400 * time.Millisecond)
		}
		return &controlpb.IsConnectedResponse{Connected: true}, nil
	}
	now := time.Now()
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	r := endpoint.NewRegistry(endpoint.Options{Now: clock})
	addr := serveControl(t, s)
	config := gatedDaemon(t, addr, r).WithoutEndpointProbes()
	if _, err := config.IsVMRunning(context.Background()); !errors.Is(err, endpoint.ErrUnreachable) {
		t.Fatalf("first call: %v, want unreachable", err)
	}
	mu.Lock()
	silent = false
	mu.Unlock()
	clockMu.Lock()
	now = now.Add(10 * time.Minute)
	clockMu.Unlock()
	calls := s.calls.Load()
	if _, err := config.IsVMRunning(context.Background()); !errors.Is(err, endpoint.ErrUnreachable) {
		t.Fatalf("call without probes after the hold: %v, want unreachable", err)
	}
	if n := s.calls.Load() - calls; n != 0 {
		t.Fatalf("a provider without probes sent %d calls to a held address", n)
	}
	target := &Provider{client: config.client, agentID: config.agentID, endpoints: r,
		endpointKey: config.endpointKey, connectedTimeout: 2 * time.Second}
	if running, err := target.IsVMRunning(context.Background()); err != nil || !running {
		t.Fatalf("probe: %v, %v; want true", running, err)
	}
	if running, err := config.IsVMRunning(context.Background()); err != nil || !running {
		t.Fatalf("call without probes after the probe answered: %v, %v; want true", running, err)
	}
}

func TestIsConnectedOutcome(t *testing.T) {
	bg := context.Background()
	canceled, cancel := context.WithCancel(bg)
	cancel()
	refused := status.Error(codes.Unavailable,
		`connection error: desc = "transport: Error while dialing: dial tcp 10.0.0.9:50051: connect: connection refused"`)
	closed := status.Error(codes.Unavailable, "error reading from server: EOF")
	deadline := status.Error(codes.DeadlineExceeded, "context deadline exceeded")
	for _, tc := range []struct {
		name        string
		ctx         context.Context
		callerFirst bool
		err         error
		want        endpoint.Outcome
	}{
		{"answer", bg, false, nil, endpoint.Reached},
		{"error status", bg, false, status.Error(codes.Internal, "redis is down"), endpoint.Reached},
		{"refused", bg, false, refused, endpoint.Failed},
		{"own deadline", bg, false, deadline, endpoint.Failed},
		{"caller deadline first", bg, true, deadline, endpoint.Unknown},
		{"closed stream", bg, false, closed, endpoint.Unknown},
		{"canceled", bg, false, status.Error(codes.Canceled, "context canceled"), endpoint.Unknown},
		{"caller ended, refused", canceled, false, refused, endpoint.Unknown},
	} {
		if got := isConnectedOutcome(tc.ctx, tc.callerFirst, tc.err); got != tc.want {
			t.Errorf("%s: isConnectedOutcome() = %v, want %v", tc.name, got, tc.want)
		}
	}
}
