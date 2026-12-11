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

// Package endpoint remembers the network endpoints that did not answer, so
// that calls to such an endpoint fail at once for a while instead of holding
// a reconcile worker until their timeout.
//
// Each controller has one reconcile worker. Without this state, every object
// behind an endpoint that does not answer spends the full request timeout in
// that worker, one after the other, and objects behind healthy endpoints
// wait for all of them.
package endpoint

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"sync"
	"time"

	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// HoldInitial is how long calls to an endpoint fail at once after the
	// first call that did not reach it. It is half the longest single call
	// timeout (30 s), so a dead endpoint costs a worker at most about one
	// timeout per hold, while a short outage is over within seconds.
	HoldInitial = 15 * time.Second
	// HoldMax caps the hold, which doubles after each failed probe. It bounds
	// how late a recovered endpoint is used again: at most two minutes, two
	// polls of a VRouterTarget.
	HoldMax = 2 * time.Minute
	// ProbeLease bounds how long one probe may keep the other calls waiting.
	// It is longer than the longest single gated call (a 30 s request or pod
	// exec), so a probe that runs into its own timeout still ends inside its
	// lease; a probe that never reports its end does not block the endpoint
	// for ever.
	ProbeLease = 45 * time.Second
)

// ErrUnreachable is matched by errors.Is for every UnreachableError.
var ErrUnreachable = errors.New("endpoint unreachable")

// UnreachableError reports a call that did not reach its endpoint, or that
// was not sent because the endpoint did not answer a recent call.
type UnreachableError struct {
	// Endpoint is the key of the endpoint, for example https://pve1:8006.
	Endpoint string
	// Since is when the endpoint stopped answering: the first failed call of
	// this episode. It does not change while the episode lasts.
	Since time.Time
	// RetryAt is the earliest time a call is sent to the endpoint again.
	RetryAt time.Time
	// Err is the error of the call that did not reach the endpoint; nil when
	// the call was not sent.
	Err error
}

func (e *UnreachableError) Error() string {
	msg := fmt.Sprintf("endpoint %s is not reachable since %s; calls to it fail at once until %s",
		e.Endpoint, e.Since.UTC().Format(time.RFC3339), e.RetryAt.UTC().Format(time.RFC3339))
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

func (e *UnreachableError) Unwrap() error { return e.Err }

// Is makes errors.Is(err, ErrUnreachable) true.
func (e *UnreachableError) Is(target error) bool { return target == ErrUnreachable }

// Options sets the time values of a Registry. A zero field takes the
// package default; tests set short values and a simulated clock.
type Options struct {
	Now         func() time.Time
	HoldInitial time.Duration
	HoldMax     time.Duration
	ProbeLease  time.Duration
}

// Registry keeps the state of the endpoints that did not answer. One
// Registry is shared by every controller of the operator, so a failure seen
// by one controller spares the others. It is safe for concurrent use. The
// state lives in memory only: an operator restart forgets it, which costs
// one timeout per dead endpoint.
type Registry struct {
	opts   Options
	mu     sync.Mutex
	states map[string]*state
}

// state is the record of one endpoint that did not answer. An endpoint that
// answers has no record.
type state struct {
	since   time.Time
	retryAt time.Time
	hold    time.Duration
	// probeStart is set while one call, the probe, is let through after
	// retryAt; zero otherwise.
	probeStart time.Time
	lastErr    string
}

// NewRegistry returns an empty Registry.
func NewRegistry(opts Options) *Registry {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.HoldInitial <= 0 {
		opts.HoldInitial = HoldInitial
	}
	if opts.HoldMax <= 0 {
		opts.HoldMax = HoldMax
	}
	if opts.ProbeLease <= 0 {
		opts.ProbeLease = ProbeLease
	}
	return &Registry{opts: opts, states: map[string]*state{}}
}

// Attempt is one call that the Registry let through. The caller must call
// End with the call's outcome.
type Attempt struct {
	r     *Registry
	key   string
	probe bool
	start time.Time
}

// Begin asks whether a call to the endpoint key may be sent now. It returns
// an *UnreachableError, and no Attempt, while the endpoint is held. After the
// hold, one call is let through as a probe; the others fail until the probe
// ends or its lease runs out. A nil Registry lets every call through.
func (r *Registry) Begin(key string) (*Attempt, error) {
	if r == nil {
		return nil, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.opts.Now()
	st := r.states[key]
	if st == nil {
		return &Attempt{r: r, key: key, start: now}, nil
	}
	if !st.probeStart.IsZero() && now.Before(st.probeStart.Add(r.opts.ProbeLease)) {
		return nil, &UnreachableError{Endpoint: key, Since: st.since, RetryAt: st.probeStart.Add(r.opts.ProbeLease)}
	}
	if now.Before(st.retryAt) {
		return nil, &UnreachableError{Endpoint: key, Since: st.since, RetryAt: st.retryAt}
	}
	st.probeStart = now
	return &Attempt{r: r, key: key, probe: true, start: now}, nil
}

// Outcome is what a call's result says about its endpoint.
type Outcome int

const (
	// Reached: the endpoint answered, whatever the answer was.
	Reached Outcome = iota
	// Failed: the call got no answer: the connection was refused or reset,
	// the name did not resolve, or a timeout passed.
	Failed
	// Unknown: the call ended for a reason that says nothing about the
	// endpoint, such as a caller that canceled it.
	Unknown
)

// End records the outcome of the call and returns the error to give the
// caller: err itself, or for a Failed outcome an *UnreachableError that
// wraps it. A nil Attempt returns err.
func (a *Attempt) End(ctx context.Context, outcome Outcome, err error) error {
	if a == nil {
		return err
	}
	r := a.r
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.opts.Now()
	log := logf.FromContext(ctx)
	st := r.states[a.key]
	ownsProbe := st != nil && a.probe && st.probeStart.Equal(a.start)
	switch outcome {
	case Reached:
		if st != nil {
			delete(r.states, a.key)
			log.Info("endpoint reachable again", "endpoint", a.key,
				"downFor", now.Sub(st.since).Round(time.Second).String())
		}
		return err
	case Unknown:
		if ownsProbe {
			// Let the next call probe at once.
			st.probeStart = time.Time{}
		}
		return err
	}
	cause := ""
	if err != nil {
		cause = err.Error()
	}
	switch {
	case st == nil:
		st = &state{since: a.start, hold: r.opts.HoldInitial, retryAt: now.Add(r.opts.HoldInitial), lastErr: cause}
		r.states[a.key] = st
		log.Info("endpoint unreachable; calls to it fail at once until the next probe",
			"endpoint", a.key, "retryAt", st.retryAt.UTC().Format(time.RFC3339), "error", cause)
	case ownsProbe:
		st.hold = min(2*st.hold, r.opts.HoldMax)
		st.retryAt = now.Add(st.hold)
		st.probeStart = time.Time{}
		st.lastErr = cause
		log.Info("endpoint probe failed; calls to it fail at once until the next probe",
			"endpoint", a.key, "downSince", st.since.UTC().Format(time.RFC3339),
			"retryAt", st.retryAt.UTC().Format(time.RFC3339), "error", cause)
	default:
		// A call that started before the endpoint was marked: the episode
		// and its hold stay.
		st.lastErr = cause
	}
	return &UnreachableError{Endpoint: a.key, Since: st.since, RetryAt: st.retryAt, Err: err}
}

// IsTLSFailure reports whether err is a failure of the TLS handshake that
// the endpoint answered: a certificate it presented was rejected, or it sent
// a TLS alert or a record that is not TLS. Such an endpoint is reachable,
// and the error must keep its own message.
func IsTLSFailure(err error) bool {
	var (
		verifyErr   *tls.CertificateVerificationError
		unknownAuth x509.UnknownAuthorityError
		hostname    x509.HostnameError
		invalid     x509.CertificateInvalidError
		alert       tls.AlertError
		record      tls.RecordHeaderError
	)
	return errors.As(err, &verifyErr) || errors.As(err, &unknownAuth) || errors.As(err, &hostname) ||
		errors.As(err, &invalid) || errors.As(err, &alert) || errors.As(err, &record)
}

// Combine returns the error of a call that was tried on several endpoints
// in turn and failed on each; errs holds the error of each endpoint. When
// every endpoint was unreachable, it is the *UnreachableError with the
// earliest RetryAt, so the caller tries again as soon as any endpoint may
// answer. Otherwise it is the last error that is not an *UnreachableError,
// so an answer such as an authentication or TLS error keeps its message.
func Combine(errs []error) error {
	var earliest *UnreachableError
	var other error
	for _, err := range errs {
		var u *UnreachableError
		if errors.As(err, &u) {
			if earliest == nil || u.RetryAt.Before(earliest.RetryAt) {
				earliest = u
			}
			continue
		}
		other = err
	}
	if other != nil || earliest == nil {
		return other
	}
	return earliest
}
