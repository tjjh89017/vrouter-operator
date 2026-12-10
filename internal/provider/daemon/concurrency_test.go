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
	"fmt"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	controlpb "github.com/tjjh89017/vrouter-daemon/gen/go/controlpb"
)

// TestExecScript_ConcurrentProviders runs ExecScript and GetExecStatus from
// many goroutines at once. The package-level exec registry is shared: the
// ApplyConfig goroutines of earlier dispatches write to it while later
// dispatches and polls read it, and the VRouterTarget and VRouterConfig
// controllers both build providers. Run it with -race. Each handle must be
// unique and must return the result of its own ApplyConfig call.
func TestExecScript_ConcurrentProviders(t *testing.T) {
	const n = 16
	client := &fakeControlServiceClient{
		applyConfigFn: func(_ context.Context, in *controlpb.ApplyConfigRequest) (*controlpb.ApplyConfigResponse, error) {
			return &controlpb.ApplyConfigResponse{Stdout: in.AgentId}, nil
		},
	}

	type result struct {
		agentID string
		pid     int64
		stdout  string
		err     error
	}
	results := make(chan result, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			agentID := fmt.Sprintf("agent-%d", i)
			p := &Provider{client: client, agentID: agentID, timeoutSeconds: 60}
			pid, err := p.ExecScript(context.Background(), "set system host-name test", "", true)
			if err != nil {
				results <- result{agentID: agentID, err: err}
				return
			}
			deadline := time.Now().Add(2 * time.Second)
			for {
				status, err := p.GetExecStatus(context.Background(), pid)
				if err != nil {
					results <- result{agentID: agentID, pid: pid, err: err}
					return
				}
				if status.Exited {
					results <- result{agentID: agentID, pid: pid, stdout: status.Stdout}
					return
				}
				if time.Now().After(deadline) {
					results <- result{agentID: agentID, pid: pid, err: errors.New("exec did not complete")}
					return
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
	wg.Wait()
	close(results)

	seen := make(map[int64]string, n)
	for r := range results {
		if r.err != nil {
			t.Errorf("%s: %v", r.agentID, r.err)
			continue
		}
		if r.stdout != r.agentID {
			t.Errorf("%s: stdout = %q, want the result of its own ApplyConfig call", r.agentID, r.stdout)
		}
		if other, dup := seen[r.pid]; dup {
			t.Errorf("handle %d given to both %s and %s", r.pid, other, r.agentID)
		}
		seen[r.pid] = r.agentID
	}
}

// TestGetConn_ConcurrentSameAddress checks that parallel callers for one
// address, such as the VRouterTarget and VRouterConfig controllers, share a
// single cached connection.
func TestGetConn_ConcurrentSameAddress(t *testing.T) {
	const addr = "127.0.0.1:1"
	t.Cleanup(func() {
		connMu.Lock()
		defer connMu.Unlock()
		if conn, ok := connMap[addr]; ok {
			_ = conn.Close()
			delete(connMap, addr)
		}
	})

	const n = 16
	conns := make([]*grpc.ClientConn, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			conns[i], errs[i] = getConn(addr)
		})
	}
	wg.Wait()

	for i := range n {
		if errs[i] != nil {
			t.Fatalf("getConn #%d: %v", i, errs[i])
		}
		if conns[i] != conns[0] {
			t.Fatalf("getConn #%d returned a different connection", i)
		}
	}
}
