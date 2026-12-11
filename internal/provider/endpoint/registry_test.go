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
	"syscall"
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
	a, err := r.Begin(context.Background(), key)
	if err != nil {
		t.Fatalf("Begin() = %v, want a call let through", err)
	}
	return a.End(context.Background(), Failed, errDial)
}

func held(t *testing.T, r *Registry) *UnreachableError {
	t.Helper()
	a, err := r.Begin(context.Background(), key)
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
		a, err := r.Begin(context.Background(), key)
		if err != nil {
			t.Fatal(err)
		}
		want := errors.New("HTTP 401: no ticket")
		if got := a.End(context.Background(), outcome, want); got != want {
			t.Fatalf("End(%v) = %v, want the call error unchanged", outcome, got)
		}
		if _, err := r.Begin(context.Background(), key); err != nil {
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
			if a, err := r.Begin(context.Background(), key); err == nil {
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

// An answer ends the hold at once. A failure in the HoldMax after the answer
// continues the outage: the same start and cause, and the doubled hold, so
// an endpoint that answers some calls and not others is not tried again
// after HoldInitial each time. After HoldMax a failure starts a new outage.
func TestProbeAnswerEndsTheOutage(t *testing.T) {
	c := newClock()
	r := NewRegistry(Options{Now: c.Now})
	_ = fail(t, r)
	c.Advance(HoldInitial)
	_ = fail(t, r) // hold is now 30 s
	c.Advance(30 * time.Second)
	a, err := r.Begin(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.End(context.Background(), Reached, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Begin(context.Background(), key); err != nil {
		t.Fatalf("endpoint held after its probe answered: %v", err)
	}
	start := c.Now().Add(-HoldInitial - 30*time.Second)
	c.Advance(time.Minute)
	var u *UnreachableError
	if !errors.As(fail(t, r), &u) {
		t.Fatal("no *UnreachableError")
	}
	if !u.Since.Equal(start) || u.Cause != "connection timed out" || u.RetryAt.Sub(c.Now()) != time.Minute {
		t.Fatalf("a failure 1m after the answer: since %v cause %q hold %v; want %v, the first cause and 1m",
			u.Since, u.Cause, u.RetryAt.Sub(c.Now()), start)
	}
	c.Advance(time.Minute)
	a, err = r.Begin(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	_ = a.End(context.Background(), Reached, nil)
	c.Advance(HoldMax)
	restart := c.Now()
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
	a, err := r.Begin(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	canceled := fmt.Errorf("request: %w", context.Canceled)
	if got := a.End(context.Background(), Unknown, canceled); got != canceled {
		t.Fatalf("End() = %v, want the cancel error unchanged", got)
	}
	next, err := r.Begin(context.Background(), key)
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
	if _, err := r.Begin(context.Background(), key); err != nil { // a probe that never calls End
		t.Fatal(err)
	}
	c.Advance(ProbeLease - time.Second)
	_ = held(t, r)
	c.Advance(time.Second)
	if a, err := r.Begin(context.Background(), key); err != nil || !a.probe {
		t.Fatalf("Begin() after the lease = %v, %v; want a new probe", a, err)
	}
}

func TestLateFailureOfAnOlderCallKeepsTheHold(t *testing.T) {
	c := newClock()
	r := NewRegistry(Options{Now: c.Now})
	older, err := r.Begin(context.Background(), key)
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
	a, err := r.Begin(context.Background(), key)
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
	sent := &UnreachableError{Endpoint: "https://c:8006", RetryAt: now.Add(time.Hour), Err: errDial}
	if err := Combine([]error{early, sent, late}); !errors.As(err, &u) || u != sent || u.Skipped() {
		t.Fatalf("skipped and sent: Combine() = %v, want the sent call, so the result is not Skipped", err)
	}
}

// A caller that does not probe is held after the hold too, until a caller
// that probes gets an answer; it does not take the probe from that caller.
func TestCallerWithoutProbesWaitsForAProbe(t *testing.T) {
	c := newClock()
	r := NewRegistry(Options{Now: c.Now})
	_ = fail(t, r)
	noProbes := WithoutProbes(context.Background())
	for range 10 {
		c.Advance(time.Minute)
		if a, err := r.Begin(noProbes, key); err == nil {
			t.Fatalf("a caller without probes was let through (probe=%v)", a.probe)
		}
	}
	a, err := r.Begin(context.Background(), key)
	if err != nil || !a.probe {
		t.Fatalf("Begin() of a prober = %v, %v; want the probe", a, err)
	}
	if _, err := r.Begin(noProbes, key); err == nil {
		t.Fatal("a caller without probes was let through during the probe")
	}
	_ = a.End(context.Background(), Reached, nil)
	if _, err := r.Begin(noProbes, key); err != nil {
		t.Fatalf("a caller without probes is held after the probe answered: %v", err)
	}
}

// The first failed call of an outage opens the gate for a caller without
// probes too: no record exists yet.
func TestCallerWithoutProbesCanOpenTheGate(t *testing.T) {
	r := NewRegistry(Options{})
	a, err := r.Begin(WithoutProbes(context.Background()), key)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.End(context.Background(), Failed, errDial); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("End() = %v, want unreachable", err)
	}
}

// The cause of an outage is the one of its first failed call; a probe that
// fails for another reason does not change it.
func TestCauseStaysForTheOutage(t *testing.T) {
	c := newClock()
	r := NewRegistry(Options{Now: c.Now})
	a, _ := r.Begin(context.Background(), key)
	_ = a.End(context.Background(), Failed, fmt.Errorf("dial tcp 10.0.0.1:8006: connect: %w", syscall.ECONNREFUSED))
	c.Advance(HoldInitial)
	a, _ = r.Begin(context.Background(), key)
	err := a.End(context.Background(), Failed, &TimeoutError{Connect: true, After: ConnectTimeout})
	var u *UnreachableError
	if !errors.As(err, &u) || u.Cause != "connection refused" || held(t, r).Cause != "connection refused" {
		t.Fatalf("after a probe with another cause: %v, want cause %q", err, "connection refused")
	}
}

// A record that no call asks for is dropped after RecordIdleTTL, at the next
// Begin of any endpoint; a record in use stays.
func TestIdleRecordIsDropped(t *testing.T) {
	c := newClock()
	r := NewRegistry(Options{Now: c.Now})
	const used = "https://pve2:8006"
	_ = fail(t, r)
	a, _ := r.Begin(context.Background(), used)
	_ = a.End(context.Background(), Failed, errDial)
	noProbes := WithoutProbes(context.Background())
	for elapsed := time.Duration(0); elapsed < RecordIdleTTL+2*recordSweepInterval; elapsed += 15 * time.Second {
		c.Advance(15 * time.Second)
		_, _ = r.Begin(noProbes, used)
	}
	r.mu.Lock()
	_, idleKept := r.states[key]
	_, usedKept := r.states[used]
	r.mu.Unlock()
	if idleKept || !usedKept {
		t.Fatalf("after %v: idle record kept %v, used record kept %v; want false and true",
			RecordIdleTTL+2*recordSweepInterval, idleKept, usedKept)
	}
	if a, err := r.Begin(context.Background(), key); err != nil || a.probe {
		t.Fatalf("Begin() of the dropped endpoint = %v, %v; want a normal call", a, err)
	}
}

// late begins a call now and returns it, to end it after a failure.
func late(t *testing.T, r *Registry) *Attempt {
	t.Helper()
	a, err := r.Begin(context.Background(), key)
	if err != nil {
		t.Fatalf("Begin() = %v, want a call let through", err)
	}
	return a
}

// An answer of a call that began before the failure that set the hold does
// not end it, in the first outage and in one that a failure after an answer
// continues. The next probe begins after the failure and ends the hold, so
// the rule keeps a recovered endpoint held for at most one hold.
func TestLateAnswerDoesNotEndTheHold(t *testing.T) {
	c := newClock()
	r := NewRegistry(Options{Now: c.Now})

	// First outage: a fast call is in flight when a slow one fails.
	inFlight := late(t, r)
	c.Advance(time.Second)
	_ = fail(t, r)
	c.Advance(time.Second)
	if err := inFlight.End(context.Background(), Reached, nil); err != nil {
		t.Fatal(err)
	}
	_ = held(t, r)

	c.Advance(HoldInitial)
	probe := late(t, r)
	if !probe.Probe() {
		t.Fatal("the call after the hold is no probe")
	}
	_ = probe.End(context.Background(), Reached, nil)
	if r.Check(key) != nil {
		t.Fatal("the endpoint is held after its probe answered")
	}

	// Continued outage: the same, soon after the answer.
	inFlight = late(t, r)
	c.Advance(time.Second)
	_ = fail(t, r)
	c.Advance(time.Second)
	_ = inFlight.End(context.Background(), Reached, nil)
	u := held(t, r)
	if hold := u.RetryAt.Sub(c.Now().Add(-time.Second)); hold != 2*HoldInitial {
		t.Fatalf("continued outage holds for %v, want %v", hold, 2*HoldInitial)
	}
	c.Advance(2 * HoldInitial)
	probe = late(t, r)
	_ = probe.End(context.Background(), Reached, nil)
	if r.Check(key) != nil {
		t.Fatal("the endpoint is held after its probe answered")
	}
}
