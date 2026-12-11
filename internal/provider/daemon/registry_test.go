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
	"sync"
	"testing"
	"time"

	controlpb "github.com/tjjh89017/vrouter-daemon/gen/go/controlpb"

	"github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// fakeClock is a clock that moves only when the test moves it.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// clocked returns a Provider whose clock is clock and whose ApplyConfig call
// waits for release, then succeeds.
func clocked(clock *fakeClock, release <-chan struct{}) *Provider {
	return &Provider{
		client: &fakeControlServiceClient{
			applyConfigFn: func(context.Context, *controlpb.ApplyConfigRequest) (*controlpb.ApplyConfigResponse, error) {
				<-release
				return &controlpb.ApplyConfigResponse{Success: true, Stdout: "ok"}, nil
			},
		},
		agentID:        "agent-1",
		timeoutSeconds: 60,
		now:            clock.now,
	}
}

func closedChan() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

// should remove the result of an ended apply that no poll reads within
// doneEntryTTL, at the next dispatch or the next poll of another pid.
func TestExecRegistry_UnreadResultIsRemoved(t *testing.T) {
	for name, next := range map[string]func(t *testing.T, p *Provider){
		"dispatch": func(t *testing.T, p *Provider) {
			if _, err := p.ExecScript(context.Background(), "b", "", true); err != nil {
				t.Fatalf("ExecScript: %v", err)
			}
		},
		"poll": func(_ *testing.T, p *Provider) {
			_, _ = p.GetExecStatus(context.Background(), 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			clock := &fakeClock{t: time.Now()}
			p := clocked(clock, closedChan())

			pid, err := p.ExecScript(context.Background(), "a", "", true)
			if err != nil {
				t.Fatalf("ExecScript: %v", err)
			}
			waitEntryDone(t, pid)

			clock.advance(doneEntryTTL + time.Second)
			next(t, p)
			if _, ok := execMap.Load(pid); ok {
				t.Fatalf("entry of pid %d is still there %s after its call ended", pid, doneEntryTTL+time.Second)
			}
			if _, err := p.GetExecStatus(context.Background(), pid); !errors.Is(err, types.ErrExecResultLost) {
				t.Fatalf("GetExecStatus error %v, want ErrExecResultLost", err)
			}
		})
	}
}

// should give the result to a poll within doneEntryTTL after the call
// ended, and keep an apply whose call has not ended however long it runs.
func TestExecRegistry_ResultReadInTime(t *testing.T) {
	clock := &fakeClock{t: time.Now()}
	release := make(chan struct{})
	p := clocked(clock, release)

	pid, err := p.ExecScript(context.Background(), "a", "", true)
	if err != nil {
		t.Fatalf("ExecScript: %v", err)
	}
	clock.advance(2 * doneEntryTTL)
	if st, err := p.GetExecStatus(context.Background(), pid); err != nil || st.Exited {
		t.Fatalf("running apply: status %+v, error %v, want a running apply", st, err)
	}

	close(release)
	waitEntryDone(t, pid)
	clock.advance(doneEntryTTL - time.Second)
	st, err := p.GetExecStatus(context.Background(), pid)
	if err != nil || !st.Succeeded() || st.Stdout != "ok" {
		t.Fatalf("poll in time: status %+v, error %v, want the result", st, err)
	}
}
