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
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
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
// by answering: a TLS failure, or a refused protocol upgrade. A caller that
// canceled the request learns nothing. A request that got no connection, an
// upgrade that got no answer, and a request that waited at least nine tenths
// of its timeout are Failed. A request on an open connection that a shorter
// deadline of the caller ended is Unknown: the endpoint may only be slow,
// for example a guest agent call that the server is still waiting for.
func HTTPOutcome(ctx context.Context, res RequestResult) Outcome {
	var upgradeErr *httpstream.UpgradeFailureError
	switch {
	case res.Err == nil, IsTLSFailure(res.Err), errors.As(res.Err, &upgradeErr):
		return Reached
	case errors.Is(ctx.Err(), context.Canceled):
		return Unknown
	case !res.Connected, res.Upgrade:
		return Failed
	case res.Timeout > 0 && res.Elapsed >= res.Timeout*9/10:
		return Failed
	case errors.Is(res.Err, context.DeadlineExceeded), errors.Is(res.Err, context.Canceled):
		return Unknown
	}
	return Failed
}

// WrapTransport returns rt behind the gate of r: a request to an endpoint
// that is held fails at once with an *UnreachableError, and the outcome of
// every request that is sent is recorded. A request that is not a protocol
// upgrade is bounded by timeout, from its start to the close of its body,
// when timeout is positive. The client must not set its own Timeout: on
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
	attempt, err := t.r.Begin(Key(req.URL))
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	var connected atomic.Bool
	ctx := req.Context()
	traced := req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	}))
	// The WebSocket transport of client-go removes the protocol header from
	// the request it is given, so read it first.
	upgrade := req.Header.Get("Upgrade") != "" || req.Header.Get("Sec-WebSocket-Protocol") != ""
	cancel := context.CancelFunc(func() {})
	if t.timeout > 0 && !upgrade {
		var timed context.Context
		timed, cancel = context.WithTimeoutCause(traced.Context(), t.timeout, errRequestTimeout)
		traced = traced.WithContext(timed)
	}
	start := time.Now()
	resp, err := t.next.RoundTrip(traced)
	if err != nil {
		if errors.Is(context.Cause(traced.Context()), errRequestTimeout) {
			err = fmt.Errorf("%w after %s: %w", errRequestTimeout, t.timeout, err)
		}
		cancel()
	} else {
		resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	}
	res := RequestResult{
		Err:       err,
		Upgrade:   upgrade,
		Connected: connected.Load(),
		Elapsed:   time.Since(start),
		Timeout:   t.timeout,
	}
	return resp, attempt.End(ctx, HTTPOutcome(ctx, res), err)
}

// errRequestTimeout is the cause of a request that the gated transport ended
// at its timeout.
var errRequestTimeout = errors.New("request timeout exceeded")

// cancelOnClose ends the timeout of a request when its body is closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnClose) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// WrappedRoundTripper returns the transport that t wraps, so client-go can
// find the transport below the gate.
func (t *gatedTransport) WrappedRoundTripper() http.RoundTripper { return t.next }
