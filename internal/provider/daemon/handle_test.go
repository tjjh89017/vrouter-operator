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
	"sync/atomic"
	"testing"
	"time"

	controlpb "github.com/tjjh89017/vrouter-daemon/gen/go/controlpb"

	"github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// answering returns a Provider for agentID at address whose ApplyConfig call
// answers with exit code exitCode.
func answering(address, agentID string, exitCode int32) *Provider {
	return &Provider{
		client: &fakeControlServiceClient{
			applyConfigFn: func(context.Context, *controlpb.ApplyConfigRequest) (*controlpb.ApplyConfigResponse, error) {
				return &controlpb.ApplyConfigResponse{Success: exitCode == 0, ExitCode: exitCode, Stdout: agentID}, nil
			},
		},
		address:        address,
		agentID:        agentID,
		timeoutSeconds: 60,
	}
}

// waitEntryDone waits until the background call of pid has ended, without a
// poll that would release the entry.
func waitEntryDone(t *testing.T, pid int64) {
	t.Helper()
	v, ok := execMap.Load(pid)
	if !ok {
		t.Fatalf("no entry for pid %d", pid)
	}
	select {
	case <-v.(*execEntry).done:
	case <-time.After(5 * time.Second):
		t.Fatalf("exec pid %d did not complete", pid)
	}
}

// should give "result lost" to a config whose status holds a pid of an
// earlier operator process, also when the new process gave the same pid to
// an apply to another router, and keep that result for its own config.
func TestGetExecStatus_PIDFromEarlierProcess(t *testing.T) {
	pB := answering("daemon:9090", "router-b", 1)
	pA := answering("daemon:9090", "router-a", 0)

	// Earlier process: config B is dispatched to router b.
	start := atomic.LoadInt64(&pidSeq)
	pidB, err := pB.ExecScript(context.Background(), "b", "", true)
	if err != nil {
		t.Fatalf("ExecScript B: %v", err)
	}
	waitEntryDone(t, pidB)

	// Restart: the registry is empty, and the counter starts at the same
	// value, the worst case of the random start.
	execMap.Clear()
	atomic.StoreInt64(&pidSeq, start)

	// New process: config A is dispatched first, to router a.
	pidA, err := pA.ExecScript(context.Background(), "a", "", true)
	if err != nil {
		t.Fatalf("ExecScript A: %v", err)
	}
	if pidA != pidB {
		t.Fatalf("pid A %d, pid B %d: the test needs the same pid", pidA, pidB)
	}
	waitEntryDone(t, pidA)

	if st, err := pB.GetExecStatus(context.Background(), pidB); !errors.Is(err, types.ErrExecResultLost) {
		t.Fatalf("config B polls pid %d: status %+v, error %v, want ErrExecResultLost", pidB, st, err)
	}
	st, err := pA.GetExecStatus(context.Background(), pidA)
	if err != nil || !st.Succeeded() || st.Stdout != "router-a" {
		t.Fatalf("config A polls pid %d: status %+v, error %v, want the success of router a", pidA, st, err)
	}
}

// should start the pid counter of each process at a random value in a range
// that the counters from zero of earlier versions never reach and that a
// JSON number carries without loss.
func TestRandomPIDStart(t *testing.T) {
	seen := map[int64]bool{}
	for range 100 {
		v := randomPIDStart()
		if v < pidStartMin || v >= pidStartMin+1<<pidStartBits {
			t.Fatalf("start %d is outside [2^32, 2^32+2^51)", v)
		}
		seen[v] = true
	}
	if len(seen) < 99 {
		t.Fatalf("100 starts gave %d values, want random values", len(seen))
	}
	if v := atomic.LoadInt64(&pidSeq); v < pidStartMin {
		t.Fatalf("pidSeq %d is below 2^32", v)
	}
}

// should not give the result of an apply to one agent to a Provider of
// another agent or another daemon address, and keep it for its own target.
func TestGetExecStatus_OtherTarget(t *testing.T) {
	pA := answering("daemon:9090", "router-a", 0)
	pid, err := pA.ExecScript(context.Background(), "a", "", true)
	if err != nil {
		t.Fatalf("ExecScript: %v", err)
	}
	waitEntryDone(t, pid)

	for _, other := range []*Provider{
		answering("daemon:9090", "router-b", 0),
		answering("other-daemon:9090", "router-a", 0),
	} {
		if st, err := other.GetExecStatus(context.Background(), pid); !errors.Is(err, types.ErrExecResultLost) {
			t.Fatalf("%s at %s polls pid %d: status %+v, error %v, want ErrExecResultLost",
				other.agentID, other.address, pid, st, err)
		}
	}
	st, err := pA.GetExecStatus(context.Background(), pid)
	if err != nil || st.Stdout != "router-a" {
		t.Fatalf("own poll: status %+v, error %v, want the result of router a", st, err)
	}
}
