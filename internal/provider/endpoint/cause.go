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
	"errors"
	"fmt"
	"net"
	"strings"
	"syscall"
	"time"
)

// TimeoutError is a call that a bound of the gate or of the caller ended
// before the endpoint connected or answered.
type TimeoutError struct {
	// Connect is set when the call had no connection when the bound ended
	// it: the name lookup, the TCP connect or the TLS handshake was not done.
	// Otherwise the bound ended the wait for the answer.
	Connect bool
	// After is the bound.
	After time.Duration
	// Err is the error of the call, if any.
	Err error
}

func (e *TimeoutError) cause() string {
	if e.Connect {
		return fmt.Sprintf("no connection within %s", e.After)
	}
	return fmt.Sprintf("no answer within %s", e.After)
}

func (e *TimeoutError) Error() string {
	if e.Err == nil {
		return e.cause()
	}
	return e.cause() + ": " + e.Err.Error()
}

func (e *TimeoutError) Unwrap() error { return e.Err }

const (
	causeRefused     = "connection refused"
	causeNoHost      = "no such host"
	causeNoRoute     = "no route to host"
	causeUnreachable = "network is unreachable"
	causeReset       = "connection reset"
)

// causeTexts are the stable texts of the network errors that the error
// message of a call can carry, also inside the text of a gRPC status, in
// the order they are looked for.
var causeTexts = []struct{ find, cause string }{
	{"TLS handshake timeout", "TLS handshake timeout"},
	{causeRefused, causeRefused},
	{causeNoHost, causeNoHost},
	{causeNoRoute, causeNoRoute},
	{causeUnreachable, causeUnreachable},
	{"connection reset by peer", causeReset},
	{"i/o timeout", "connection timed out"},
	{"deadline exceeded", "no answer in time"},
}

// describeCause returns a short text of why a call got no answer, from a
// small fixed set. It holds no address and nothing else that changes from
// call to call, so a status message that carries it is written once per
// outage.
func describeCause(err error) string {
	var timeout *TimeoutError
	if errors.As(err, &timeout) {
		return timeout.cause()
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		switch {
		case dns.IsNotFound:
			return causeNoHost
		case dns.IsTimeout:
			return "name lookup timed out"
		}
		return "name lookup failed"
	}
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return causeRefused
	case errors.Is(err, syscall.EHOSTUNREACH):
		return causeNoRoute
	case errors.Is(err, syscall.ENETUNREACH):
		return causeUnreachable
	}
	if err != nil {
		msg := err.Error()
		for _, c := range causeTexts {
			if strings.Contains(msg, c.find) {
				return c.cause
			}
		}
	}
	return "no answer"
}
