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
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"k8s.io/streaming/pkg/httpstream"
)

// Key returns the endpoint key of u: the scheme, the host in lower case and
// the port, with the default port of the scheme filled in. A WebSocket URL
// has the key of the HTTP URL it upgrades from.
func Key(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "wss":
		scheme = "https"
	case "ws":
		scheme = "http"
	}
	port := u.Port()
	if port == "" {
		port = "443"
		if scheme == "http" {
			port = "80"
		}
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}

// RequestResult is what a gated transport saw of one HTTP round trip.
type RequestResult struct {
	// Err is the error of the round trip; nil when a response came.
	Err error
	// Upgrade is set for a protocol upgrade, such as the WebSocket of a pod
	// exec. A working server answers an upgrade at once.
	Upgrade bool
	// Connected is set once a connection to the endpoint was obtained.
	Connected bool
	// Elapsed is the time from the start of the round trip to its end.
	Elapsed time.Duration
	// Timeout is the request timeout of the client; zero when unknown.
	Timeout time.Duration
}

// HTTPOutcome classifies one HTTP round trip that the caller started with
// ctx. Any response is Reached, and so is an error that the endpoint caused
// by answering: a TLS failure, or a refused protocol upgrade. A request
// that got no connection within nine tenths of its timeout is Failed, also
// when a deadline of the caller ended it: the deadline of a pod exec, which
// bounds the upgrade, is such a deadline. Apart from that, a caller whose
// own context ended learns nothing, at any stage of the request: on a
// connection, an upgrade that the caller's deadline cut may only wait for a
// slow kubelet, and a request may wait for a guest agent call. A connection
// that the endpoint closed or reset without an answer is Unknown: the
// endpoint is alive at the TCP level, and the call cost no wait. Every other
// error is Failed: no connection, or no answer within the own timeout of the
// gate.
func HTTPOutcome(ctx context.Context, res RequestResult) Outcome {
	var upgradeErr *httpstream.UpgradeFailureError
	switch {
	case res.Err == nil, IsTLSFailure(res.Err), errors.As(res.Err, &upgradeErr):
		return Reached
	case errors.Is(ctx.Err(), context.Canceled):
		return Unknown
	case !res.Connected && res.Timeout > 0 && res.Elapsed >= res.Timeout*9/10:
		return Failed
	case ctx.Err() != nil, callerDeadlinePassed(ctx):
		return Unknown
	case res.Connected && closedByPeer(res.Err):
		return Unknown
	}
	return Failed
}

// callerDeadlinePassed reports whether the deadline of ctx has passed. The
// WebSocket dialer sets that deadline on the connection, so a read can fail
// with a timeout a moment before ctx reports its end.
func callerDeadlinePassed(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ok && !time.Now().Before(deadline)
}

// closedByPeer reports whether err is a connection that the other side
// closed or reset.
func closedByPeer(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNABORTED) || serverClosedIdle(err)
}

// serverClosedIdle reports whether err is the error of the Go transport for
// a request sent on a kept-alive connection that the server closed while
// it was idle. net/http has no exported form of this error, so only its
// text identifies it.
func serverClosedIdle(err error) bool {
	return strings.Contains(err.Error(), "http: server closed idle connection")
}

// WrapTransport returns rt behind the gate of r: a request to an endpoint
// that is held fails at once with an *UnreachableError, and the outcome of
// every request that is sent is recorded. A request that is not a protocol
// upgrade is bounded by timeout, from its start to the close of its body,
// when timeout is positive. Every request must also connect within the
// ConnectTimeout of r. The client must not set its own Timeout: on
// that timeout http.Client replaces the error with its text, and the caller
// could no longer find the *UnreachableError in it. A nil Registry returns
// rt.
func (r *Registry) WrapTransport(rt http.RoundTripper, timeout time.Duration) http.RoundTripper {
	if r == nil {
		return rt
	}
	return &gatedTransport{r: r, next: rt, timeout: timeout}
}

type gatedTransport struct {
	r       *Registry
	next    http.RoundTripper
	timeout time.Duration
}

func (t *gatedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	attempt, err := t.r.Begin(ctx, Key(req.URL))
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	var connected atomic.Bool
	start := time.Now()
	stages := &connectStages{start: start}
	callCtx, cancelCall := context.WithCancelCause(httptrace.WithClientTrace(ctx, stages.trace(&connected)))
	// The WebSocket transport of client-go removes the protocol header from
	// the request it is given, so read it first.
	upgrade := req.Header.Get("Upgrade") != "" || req.Header.Get("Sec-WebSocket-Protocol") != ""
	stopTimeout := func() bool { return false }
	if t.timeout > 0 && !upgrade {
		// The cause is decided when the timeout passes, so it can tell a
		// request that never connected from one without an answer.
		stopTimeout = time.AfterFunc(t.timeout, func() {
			cancelCall(&TimeoutError{Connect: !connected.Load(), After: t.timeout})
		}).Stop
	}
	// release ends the bounds of the request. An upgraded connection keeps
	// them until the caller's context ends, as a cancel would close it.
	release := func() {
		stopTimeout()
		cancelCall(nil)
	}
	bound := t.r.opts.ConnectTimeout
	stopConnectBound := time.AfterFunc(bound, func() {
		if !connected.Load() {
			cancelCall(&TimeoutError{Connect: true, After: bound})
		}
	}).Stop
	resp, err := t.next.RoundTrip(req.WithContext(callCtx))
	stopConnectBound()
	if err != nil {
		var timeout *TimeoutError
		if !errors.As(err, &timeout) && errors.As(context.Cause(callCtx), &timeout) {
			err = &TimeoutError{Connect: timeout.Connect, After: timeout.After, Err: err}
		}
		release()
	} else if !upgrade {
		resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: release}
	}
	res := RequestResult{
		Err:       err,
		Upgrade:   upgrade,
		Connected: connected.Load(),
		Elapsed:   time.Since(start),
		Timeout:   t.timeout,
	}
	if attempt != nil {
		attempt.stage = stages.String()
	}
	return resp, attempt.End(ctx, HTTPOutcome(ctx, res), err)
}

// connectStages records how far the connection set-up of one request came,
// with the time from the start of the request to each stage, so the log of
// a held endpoint tells a slow name lookup from a slow TCP connect or TLS
// handshake. The trace callbacks can run on other goroutines.
type connectStages struct {
	start time.Time
	mu    sync.Mutex
	done  []string
}

func (c *connectStages) add(stage string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		stage += " failed"
	}
	c.done = append(c.done, fmt.Sprintf("%s after %s", stage, time.Since(c.start).Round(time.Millisecond)))
}

func (c *connectStages) trace(connected *atomic.Bool) *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		DNSDone:           func(i httptrace.DNSDoneInfo) { c.add("lookup done", i.Err) },
		ConnectDone:       func(_, _ string, err error) { c.add("connect done", err) },
		TLSHandshakeStart: func() { c.add("TLS started", nil) },
		TLSHandshakeDone:  func(_ tls.ConnectionState, err error) { c.add("TLS done", err) },
		GotConn: func(i httptrace.GotConnInfo) {
			connected.Store(true)
			if i.Reused {
				c.add("reused connection", nil)
			}
		},
	}
}

// String lists the stages reached, in order.
func (c *connectStages) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.done) == 0 {
		return "no stage done"
	}
	return strings.Join(c.done, ", ")
}

// cancelOnClose ends the timeout of a request when its body is closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel func()
}

func (b *cancelOnClose) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// WrappedRoundTripper returns the transport that t wraps, so client-go can
// find the transport below the gate.
func (t *gatedTransport) WrappedRoundTripper() http.RoundTripper { return t.next }
