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

	"github.com/go-logr/logr"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// HoldInitial is how long calls to an endpoint fail at once after the
	// first call that did not reach it. It is half the longest single call
	// timeout (30 s), so a dead endpoint costs a prober at most about one
	// timeout per hold, while a short outage is over within seconds.
	HoldInitial = 15 * time.Second
	// HoldMax caps the hold, which doubles after each failed probe. It bounds
	// how late a recovered endpoint is used again: at most two minutes, two
	// polls of a VRouterTarget. It is also how long the record of an endpoint
	// stays after its first answer: a call that gets no answer in that time
	// continues the outage with the doubled hold, so an endpoint that answers
	// some requests and not others does not start at HoldInitial each time.
	HoldMax = 2 * time.Minute
	// ProbeLease bounds how long one probe may keep the other calls waiting.
	// It is longer than the longest single gated call (a 30 s request or pod
	// exec), so a probe that runs into its own timeout still ends inside its
	// lease; a probe that never reports its end does not block the endpoint
	// for ever.
	ProbeLease = 45 * time.Second
	// ConnectTimeout bounds the connection set-up of every gated request: the
	// name lookup, the TCP connect and the TLS handshake. A working endpoint
	// connects within a second; without this bound a request to an address
	// that drops packets spends its full timeout before the endpoint is held,
	// and each probe of it costs the prober as long again.
	ConnectTimeout = 10 * time.Second
	// RecordIdleTTL is how long the record of an endpoint stays when no call
	// asks for the endpoint. The keys come from user input (Proxmox
	// endpoints, kubeconfig servers, daemon addresses), so a record of an
	// endpoint that is no longer used must not stay for the life of the
	// process. It is much longer than HoldMax, so a record in use is never
	// dropped; a dropped record costs one timeout if the endpoint is used
	// again and is still dead.
	RecordIdleTTL = time.Hour
	// recordSweepInterval is the shortest time between two sweeps of the
	// idle records. A sweep runs in Begin, so it walks the records at most
	// this often and not on every call.
	recordSweepInterval = 10 * time.Minute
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
	// Cause is a short, stable text of why the first failed call of this
	// episode got no answer, such as "connection refused" or "no answer
	// within 30s". It names no address and no text that changes from call
	// to call, so it does not change while the episode lasts.
	Cause string
	// RetryAt is the earliest time a call is sent to the endpoint again. It
	// is in the past for a caller that does not probe once the hold is
	// over: that caller waits for a probe of another caller.
	RetryAt time.Time
	// Err is the error of the call that did not reach the endpoint; nil when
	// the call was not sent.
	Err error
}

func (e *UnreachableError) Error() string {
	msg := fmt.Sprintf("endpoint %s is not reachable since %s (%s); calls to it fail at once until it answers a probe",
		e.Endpoint, e.Since.UTC().Format(time.RFC3339), e.Cause)
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

func (e *UnreachableError) Unwrap() error { return e.Err }

// Is makes errors.Is(err, ErrUnreachable) true.
func (e *UnreachableError) Is(target error) bool { return target == ErrUnreachable }

// Skipped reports whether the call was not sent because the endpoint was
// held: such a call learned nothing about the endpoint or what is behind it.
func (e *UnreachableError) Skipped() bool { return e.Err == nil }

// Options sets the time values of a Registry. A zero field takes the
// package default; tests set short values and a simulated clock.
type Options struct {
	Now            func() time.Time
	HoldInitial    time.Duration
	HoldMax        time.Duration
	ProbeLease     time.Duration
	ConnectTimeout time.Duration
}

// Registry keeps the state of the endpoints that did not answer. One
// Registry is shared by every controller of the operator, so a failure seen
// by one controller spares the others. It is safe for concurrent use. The
// state lives in memory only: an operator restart forgets it, which costs
// one timeout per dead endpoint.
type Registry struct {
	opts      Options
	mu        sync.Mutex
	states    map[string]*state
	lastSweep time.Time
}

// state is the record of one endpoint that did not answer. An endpoint that
// answers has no record, except for HoldMax after its first answer.
type state struct {
	since   time.Time
	retryAt time.Time
	hold    time.Duration
	// probeStart is set while one call, the probe, is let through after
	// retryAt; zero otherwise.
	probeStart time.Time
	// cause describes the first failed call of the episode.
	cause string
	// lastUsed is the last time a call asked for or reported on the
	// endpoint.
	lastUsed time.Time
	// answeredAt is when a call got an answer after the outage; zero while
	// the endpoint is held. Calls are sent while it is set.
	answeredAt time.Time
	// failedAt is when the failure that set or continued the hold ended.
	// The answer of a call that began before it is older news than the
	// failure and does not end the hold.
	failedAt time.Time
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
	if opts.ConnectTimeout <= 0 {
		opts.ConnectTimeout = ConnectTimeout
	}
	return &Registry{opts: opts, states: map[string]*state{}, lastSweep: opts.Now()}
}

// noProbesKey marks a context whose calls never probe.
type noProbesKey struct{}

// WithoutProbes returns ctx marked so that calls made with it never probe a
// held endpoint: after the hold they still fail at once, until a call of a
// caller that probes gets an answer. A caller whose worker must never wait
// for a dead endpoint marks its context; the first call that finds an
// endpoint dead is not affected, as no record exists yet.
func WithoutProbes(ctx context.Context) context.Context {
	return context.WithValue(ctx, noProbesKey{}, true)
}

func probesAllowed(ctx context.Context) bool {
	noProbes, _ := ctx.Value(noProbesKey{}).(bool)
	return !noProbes
}

// Attempt is one call that the Registry let through. The caller must call
// End with the call's outcome.
type Attempt struct {
	r     *Registry
	key   string
	probe bool
	start time.Time
	// stage tells how far the connection set-up of the call came; the
	// transport sets it before End.
	stage string
}

// Probe reports whether the call is the probe of a held endpoint. A nil
// Attempt is no probe.
func (a *Attempt) Probe() bool { return a != nil && a.probe }

// Begin asks whether a call to the endpoint key may be sent now. It returns
// an *UnreachableError, and no Attempt, while the endpoint is held. After the
// hold, one call is let through as a probe, unless ctx is marked by
// WithoutProbes; the others fail until the probe ends or its lease runs out.
// A nil Registry lets every call through.
func (r *Registry) Begin(ctx context.Context, key string) (*Attempt, error) {
	if r == nil {
		return nil, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.opts.Now()
	r.sweep(now)
	st := r.record(key, now)
	if st != nil {
		st.lastUsed = now
	}
	if st == nil || !st.answeredAt.IsZero() {
		return &Attempt{r: r, key: key, start: now}, nil
	}
	held := func(retryAt time.Time) error {
		return &UnreachableError{Endpoint: key, Since: st.since, Cause: st.cause, RetryAt: retryAt}
	}
	if !st.probeStart.IsZero() && now.Before(st.probeStart.Add(r.opts.ProbeLease)) {
		return nil, held(st.probeStart.Add(r.opts.ProbeLease))
	}
	if now.Before(st.retryAt) || !probesAllowed(ctx) {
		return nil, held(st.retryAt)
	}
	st.probeStart = now
	return &Attempt{r: r, key: key, probe: true, start: now}, nil
}

// Check returns an *UnreachableError while key is held, that is from the
// first failed call until a call gets an answer, and nil otherwise. It
// sends nothing and takes no probe. A caller that does not probe uses it
// before a call whose requests cannot carry its context, such as the API
// discovery of a client, so that such a call does not probe for it. A nil
// Registry returns nil.
func (r *Registry) Check(key string) error {
	if r == nil {
		return nil
	}
	_, err := r.Begin(WithoutProbes(context.Background()), key)
	return err
}

// record returns the record of key, or nil when it has none. It drops the
// record of an endpoint that answered at least HoldMax ago. r.mu must be
// held.
func (r *Registry) record(key string, now time.Time) *state {
	st := r.states[key]
	if st != nil && !st.answeredAt.IsZero() && now.Sub(st.answeredAt) >= r.opts.HoldMax {
		delete(r.states, key)
		return nil
	}
	return st
}

// sweep drops the records that no call used for RecordIdleTTL. It walks the
// records at most once per recordSweepInterval. r.mu must be held.
func (r *Registry) sweep(now time.Time) {
	if now.Sub(r.lastSweep) < recordSweepInterval {
		return
	}
	r.lastSweep = now
	for key, st := range r.states {
		if now.Sub(st.lastUsed) >= RecordIdleTTL {
			delete(r.states, key)
		}
	}
}

// Outcome is what a call's result says about its endpoint.
type Outcome int

const (
	// Reached: the endpoint answered, whatever the answer was.
	Reached Outcome = iota
	// Failed: the call got no answer: the connection was refused or could
	// not be set up, the name did not resolve, or a timeout passed.
	Failed
	// Unknown: the call ended for a reason that says nothing certain about
	// the endpoint, such as a caller that canceled it, or a connection that
	// the endpoint closed.
	Unknown
)

// End records the outcome of the call and returns the error to give the
// caller: err itself, or for a Failed outcome an *UnreachableError that
// wraps it. A Reached outcome ends the hold only for a call that began after
// the failure that set or continued it: on an endpoint that answers some
// requests and not others, a fast call that was in flight when a slow one
// failed must not end the hold at once. The next probe begins after that
// failure, so it still ends the hold. A nil Attempt returns err.
func (a *Attempt) End(ctx context.Context, outcome Outcome, err error) error {
	if a == nil {
		return err
	}
	r := a.r
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.opts.Now()
	log := logf.FromContext(ctx)
	st := r.record(a.key, now)
	ownsProbe := st != nil && a.probe && st.probeStart.Equal(a.start)
	if st != nil {
		st.lastUsed = now
	}
	switch outcome {
	case Reached:
		if st != nil && st.answeredAt.IsZero() && !a.start.Before(st.failedAt) {
			st.answeredAt = now
			st.probeStart = time.Time{}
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
	switch {
	case st == nil:
		st = &state{since: a.start, hold: r.opts.HoldInitial, retryAt: now.Add(r.opts.HoldInitial),
			cause: describeCause(err), lastUsed: now, failedAt: now}
		r.states[a.key] = st
		a.logUnreachable(log, st)
	case !st.answeredAt.IsZero():
		// The endpoint answered a call less than HoldMax ago and fails
		// again: the outage goes on, with its start, its cause and a doubled
		// hold.
		st.answeredAt = time.Time{}
		st.failedAt = now
		st.hold = min(2*st.hold, r.opts.HoldMax)
		st.retryAt = now.Add(st.hold)
		st.probeStart = time.Time{}
		a.logUnreachable(log, st)
	case ownsProbe:
		st.failedAt = now
		st.hold = min(2*st.hold, r.opts.HoldMax)
		st.retryAt = now.Add(st.hold)
		st.probeStart = time.Time{}
		log.Info("endpoint probe failed; calls to it fail at once until it answers a probe",
			"endpoint", a.key, "downSince", st.since.UTC().Format(time.RFC3339), "cause", st.cause,
			"probeCause", describeCause(err), "retryAt", st.retryAt.UTC().Format(time.RFC3339))
	}
	// A call that started before the endpoint was marked keeps the episode
	// and its hold.
	return &UnreachableError{Endpoint: a.key, Since: st.since, Cause: st.cause, RetryAt: st.retryAt, Err: err}
}

// logUnreachable logs that the endpoint of a is held, with the stage that
// the connection set-up of the failed call reached.
func (a *Attempt) logUnreachable(log logr.Logger, st *state) {
	stage := a.stage
	if stage == "" {
		stage = "not traced"
	}
	log.Info("endpoint unreachable; calls to it fail at once until it answers a probe",
		"endpoint", a.key, "downSince", st.since.UTC().Format(time.RFC3339), "cause", st.cause,
		"stage", stage, "retryAt", st.retryAt.UTC().Format(time.RFC3339))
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
// every endpoint was unreachable, it is an *UnreachableError with the
// earliest RetryAt, so the caller tries again as soon as any endpoint may
// answer; it is one of a call that was sent when there is one, so the
// result is Skipped only when no request was sent at all. Otherwise it is
// the last error that is not an *UnreachableError, so an answer such as an
// authentication or TLS error keeps its message.
func Combine(errs []error) error {
	var earliest *UnreachableError
	var other error
	for _, err := range errs {
		var u *UnreachableError
		if !errors.As(err, &u) {
			other = err
			continue
		}
		switch {
		case earliest == nil,
			earliest.Skipped() && !u.Skipped(),
			earliest.Skipped() == u.Skipped() && u.RetryAt.Before(earliest.RetryAt):
			earliest = u
		}
	}
	if other != nil || earliest == nil {
		return other
	}
	return earliest
}
