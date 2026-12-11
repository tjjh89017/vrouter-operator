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
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// clock is a simulated clock for the Registry.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *clock { return &clock{now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

const key = "https://pve1:8006"

var errDial = errors.New("dial tcp: i/o timeout")

// fail sends one call that fails and returns the error End gave.
func fail(t *testing.T, r *Registry) error {
	t.Helper()
	a, err := r.Begin(key)
	if err != nil {
		t.Fatalf("Begin() = %v, want a call let through", err)
	}
	return a.End(context.Background(), Failed, errDial)
}

func held(t *testing.T, r *Registry) *UnreachableError {
	t.Helper()
	a, err := r.Begin(key)
	if err == nil {
		t.Fatalf("Begin() let a call through (probe=%v), want it held", a.probe)
	}
	var u *UnreachableError
	if !errors.As(err, &u) || !errors.Is(err, ErrUnreachable) {
		t.Fatalf("Begin() error = %v, want an *UnreachableError", err)
	}
	return u
}

func TestFailedCallHoldsTheEndpoint(t *testing.T) {
	c := newClock()
	r := NewRegistry(Options{Now: c.Now})
	start := c.Now()

	err := fail(t, r)
	var u *UnreachableError
	if !errors.As(err, &u) || !errors.Is(err, errDial) {
		t.Fatalf("End() = %v, want an *UnreachableError that wraps the call error", err)
	}
	if !u.Since.Equal(start) || !u.RetryAt.Equal(start.Add(HoldInitial)) {
		t.Fatalf("since %v retryAt %v, want %v and %v", u.Since, u.RetryAt, start, start.Add(HoldInitial))
	}

	c.Advance(HoldInitial - time.Second)
	if u := held(t, r); !u.RetryAt.Equal(start.Add(HoldInitial)) || u.Err != nil {
		t.Fatalf("held call: %+v", u)
	}
}

func TestAnswersAndUnknownOutcomesDoNotHold(t *testing.T) {
	r := NewRegistry(Options{Now: newClock().Now})
	for _, outcome := range []Outcome{Reached, Unknown} {
		a, err := r.Begin(key)
		if err != nil {
			t.Fatal(err)
		}
		want := errors.New("HTTP 401: no ticket")
		if got := a.End(context.Background(), outcome, want); got != want {
			t.Fatalf("End(%v) = %v, want the call error unchanged", outcome, got)
		}
		if _, err := r.Begin(key); err != nil {
			t.Fatalf("outcome %v held the endpoint: %v", outcome, err)
		}
	}
}

func TestOneProbePerHold(t *testing.T) {
	c := newClock()
	r := NewRegistry(Options{Now: c.Now})
	_ = fail(t, r)
	c.Advance(HoldInitial)

	var probes atomic.Int32
	var wg sync.WaitGroup
	attempts := make(chan *Attempt, 20)
	for range 20 {
		wg.Go(func() {
			if a, err := r.Begin(key); err == nil {
				probes.Add(1)
				attempts <- a
			}
		})
	}
	wg.Wait()
	if n := probes.Load(); n != 1 {
		t.Fatalf("%d calls let through after the hold, want exactly one probe", n)
	}
	probe := <-attempts
	if !probe.probe {
		t.Fatal("the call let through is not marked as the probe")
	}
	u := held(t, r)
	if want := c.Now().Add(ProbeLease); !u.RetryAt.Equal(want) {
		t.Fatalf("retryAt during the probe = %v, want the end of the probe lease %v", u.RetryAt, want)
	}
}

func TestFailedProbesDoubleTheHoldUpToTheCap(t *testing.T) {
	c := newClock()
	r := NewRegistry(Options{Now: c.Now})
	start := c.Now()
	_ = fail(t, r)
	hold := HoldInitial
	for _, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 2 * time.Minute} {
		c.Advance(hold)
		var u *UnreachableError
		if !errors.As(fail(t, r), &u) {
			t.Fatal("a failed probe did not return an *UnreachableError")
		}
		if got := u.RetryAt.Sub(c.Now()); got != want {
			t.Fatalf("hold after a failed probe = %v, want %v", got, want)
		}
		if !u.Since.Equal(start) {
			t.Fatalf("since = %v, want the first failure %v for the whole outage", u.Since, start)
		}
		hold = want
	}
}

func TestProbeAnswerEndsTheOutage(t *testing.T) {
	c := newClock()
	r := NewRegistry(Options{Now: c.Now})
	_ = fail(t, r)
	c.Advance(HoldInitial)
	_ = fail(t, r) // hold is now 30 s
	c.Advance(30 * time.Second)
	a, err := r.Begin(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.End(context.Background(), Reached, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Begin(key); err != nil {
		t.Fatalf("endpoint held after its probe answered: %v", err)
	}
	c.Advance(time.Minute)
	restart := c.Now()
	var u *UnreachableError
	if !errors.As(fail(t, r), &u) {
		t.Fatal("no *UnreachableError")
	}
	if !u.Since.Equal(restart) || u.RetryAt.Sub(restart) != HoldInitial {
		t.Fatalf("a new outage starts at %v with hold %v, want %v and %v", u.Since, u.RetryAt.Sub(restart), restart, HoldInitial)
	}
}

func TestCanceledProbeLetsTheNextCallProbe(t *testing.T) {
	c := newClock()
	r := NewRegistry(Options{Now: c.Now})
	_ = fail(t, r)
	c.Advance(HoldInitial)
	a, err := r.Begin(key)
	if err != nil {
		t.Fatal(err)
	}
	canceled := fmt.Errorf("request: %w", context.Canceled)
	if got := a.End(context.Background(), Unknown, canceled); got != canceled {
		t.Fatalf("End() = %v, want the cancel error unchanged", got)
	}
	next, err := r.Begin(key)
	if err != nil {
		t.Fatalf("after a canceled probe the endpoint stays probing: %v", err)
	}
	if !next.probe {
		t.Fatal("the next call is not the probe")
	}
}

func TestProbeThatNeverEndsExpiresWithItsLease(t *testing.T) {
	c := newClock()
	r := NewRegistry(Options{Now: c.Now})
	_ = fail(t, r)
	c.Advance(HoldInitial)
	if _, err := r.Begin(key); err != nil { // a probe that never calls End
		t.Fatal(err)
	}
	c.Advance(ProbeLease - time.Second)
	_ = held(t, r)
	c.Advance(time.Second)
	if a, err := r.Begin(key); err != nil || !a.probe {
		t.Fatalf("Begin() after the lease = %v, %v; want a new probe", a, err)
	}
}

func TestLateFailureOfAnOlderCallKeepsTheHold(t *testing.T) {
	c := newClock()
	r := NewRegistry(Options{Now: c.Now})
	older, err := r.Begin(key)
	if err != nil {
		t.Fatal(err)
	}
	var first *UnreachableError
	if !errors.As(fail(t, r), &first) {
		t.Fatal("no *UnreachableError")
	}
	c.Advance(5 * time.Second)
	var late *UnreachableError
	if !errors.As(older.End(context.Background(), Failed, errDial), &late) {
		t.Fatal("the late failure did not return an *UnreachableError")
	}
	if !late.RetryAt.Equal(first.RetryAt) {
		t.Fatalf("a late failure moved retryAt to %v, want %v", late.RetryAt, first.RetryAt)
	}
}

func TestNilRegistryLetsEveryCallThrough(t *testing.T) {
	var r *Registry
	a, err := r.Begin(key)
	if err != nil || a != nil {
		t.Fatalf("Begin() = %v, %v", a, err)
	}
	if got := a.End(context.Background(), Failed, errDial); got != errDial {
		t.Fatalf("End() = %v, want the call error", got)
	}
}

func TestCombine(t *testing.T) {
	now := time.Now()
	early := &UnreachableError{Endpoint: "https://a:8006", RetryAt: now.Add(time.Second)}
	late := &UnreachableError{Endpoint: "https://b:8006", RetryAt: now.Add(time.Minute)}
	auth := errors.New("HTTP 401: authentication failure")

	var u *UnreachableError
	if err := Combine([]error{fmt.Errorf("get: %w", late), early}); !errors.As(err, &u) || u != early {
		t.Fatalf("all unreachable: Combine() = %v, want the earliest retry", err)
	}
	if err := Combine([]error{early, auth, late}); err != auth {
		t.Fatalf("mixed: Combine() = %v, want the answer that is not unreachable", err)
	}
	if err := Combine(nil); err != nil {
		t.Fatalf("Combine(nil) = %v", err)
	}
}
