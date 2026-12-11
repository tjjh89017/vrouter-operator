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

// Package types defines the core Provider interface and shared types used by
// all provider implementations.
package types

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ErrExecResultLost is returned by GetExecStatus when the result of a
// previously dispatched ExecScript call can no longer be found — for example
// because the operator process restarted (in-memory registry lost) or the
// guest agent that owned the PID restarted (e.g. after a VM reboot).
//
// Callers must treat this differently from a transient error: the handle is
// gone for good, so retrying GetExecStatus with the same handle will never
// succeed. The caller should give up on the handle and re-dispatch instead
// of retrying indefinitely.
//
// Provider implementations should wrap this with fmt.Errorf("...: %w", ...)
// so context is preserved while errors.Is(err, ErrExecResultLost) still
// matches.
var ErrExecResultLost = errors.New("exec result lost (handle unknown to provider)")

// ErrInvalidTarget is the error that provider.New wraps when the
// VRouterTarget names something that the operator must not reach, such as a
// VM in another namespace of the operator's own cluster. The error text says
// what the user can change. The target stays unusable until its spec
// changes, so a caller shows the error in a status and does not retry the
// same spec.
var ErrInvalidTarget = errors.New("invalid VRouterTarget")

// ErrApplyRejected is the error that GetExecStatus wraps when the remote
// service refused the apply for a cause that a new dispatch of the same
// configuration does not change, for example a request it rejects as
// invalid. The result is final.
var ErrApplyRejected = errors.New("apply rejected")

// ErrApplyUnavailable is the error that GetExecStatus wraps when the apply
// did not reach the router, or its result did not come back, because the
// remote service or its connection was not available. The provider has
// released the handle: the caller dispatches the same configuration again.
var ErrApplyUnavailable = errors.New("apply service unavailable")

// ErrApplyUnconfirmed is the error that GetExecStatus wraps when the call
// that carried the apply failed after the router may have received it, so
// the caller cannot know whether the router applied the configuration. The
// provider has released the handle. A new dispatch can run the apply a
// second time, so the caller retries it only a few times.
var ErrApplyUnconfirmed = errors.New("apply outcome unconfirmed")

// ErrScriptTooLarge is the error that ExecScript wraps when the apply payload
// passes a size limit of the provider's transport. The provider returns it
// before any guest call. Use errors.As with *ScriptTooLargeError for details.
var ErrScriptTooLarge = errors.New("apply script too large")

// ScriptTooLargeError gives the size and the limit of an apply payload that
// a provider's transport cannot carry.
type ScriptTooLargeError struct {
	// Provider names the provider, for example "KubeVirt".
	Provider string
	// Payload names what was measured, for example "rendered apply script".
	Payload string
	// Reason names the transport limit that sets Limit.
	Reason string
	// Size and Limit are counted in Unit.
	Size, Limit int
	Unit        string
}

func (e *ScriptTooLargeError) Error() string {
	return fmt.Sprintf("%s is %d %s; the %s provider accepts at most %d %s (%s)",
		e.Payload, e.Size, e.Unit, e.Provider, e.Limit, e.Unit, e.Reason)
}

// Unwrap lets errors.Is match ErrScriptTooLarge.
func (e *ScriptTooLargeError) Unwrap() error { return ErrScriptTooLarge }

// ExecStatus represents the result of a previously started async script execution.
type ExecStatus struct {
	Exited bool
	// ExitCode is the code of a normal exit. It is -1 when the process
	// exited without an exit code, for example because a signal ended it.
	ExitCode int
	// Signal is the number of the signal that ended the process, or 0.
	Signal int
	Stdout string
	Stderr string
	// ApplyBusy is set by a provider that runs the apply script when the
	// script exited with ApplyBusyExitCode: another apply run held the guest
	// lock, and this run loaded nothing.
	ApplyBusy bool
}

// Succeeded reports whether the process exited normally with exit code 0.
func (s *ExecStatus) Succeeded() bool {
	return s.Exited && s.Signal == 0 && s.ExitCode == 0
}

// ApplyBusyExitCode is the exit code of an apply script that found another
// apply run holding the guest lock on the router. It exits before it loads
// anything. 75 is EX_TEMPFAIL of sysexits.h; neither the shell nor the
// configuration commands of the router exit with it.
const ApplyBusyExitCode = 75

// IsApplyBusy reports whether an apply script exited because another apply
// run held the guest lock on the router.
func (s *ExecStatus) IsApplyBusy() bool {
	return s.ApplyBusy
}

// TransferFailedExitCode is the exit code of the start command of an apply
// transfer that did not run the apply script, because the script could not
// be rebuilt in the guest or did not match its sha256. Only together with
// one of the transfer markers on a line of stderr does it mean that: a
// configuration command can exit with 97 as well.
const TransferFailedExitCode = 97

// The transfer markers are the stderr lines of the start command that tell
// why it did not run the apply script. The tool that failed writes its own
// message to stderr before them.
const (
	// TransferRebuildFailedMarker: the guest could not join or decompress
	// the parts into the script file, or a tool was missing. The disk may
	// be full or the directory not writable.
	TransferRebuildFailedMarker = "vrouter-apply-transfer: the apply script could not be rebuilt from the " +
		"transferred parts; it did not run"
	// TransferMismatchMarker: the rebuilt script does not have the sha256 of
	// the script that the operator sent, so a part was lost, cut, repeated
	// or changed on the way.
	TransferMismatchMarker = "vrouter-apply-transfer: the apply script rebuilt from the transferred parts " +
		"does not match the sha256 of the script the operator sent; it was removed and did not run"
)

// TransferFailure reports whether the process is a transfer start that did
// not run the apply script, and says why.
func (s *ExecStatus) TransferFailure() (string, bool) {
	if !s.Exited || s.Signal != 0 || s.ExitCode != TransferFailedExitCode {
		return "", false
	}
	for line := range strings.Lines(s.Stderr) {
		switch strings.TrimRight(line, "\r\n") {
		case TransferRebuildFailedMarker:
			return "the guest could not rebuild the apply script from the transferred parts", true
		case TransferMismatchMarker:
			return "the apply script rebuilt in the guest does not match the sha256 that the operator sent", true
		}
	}
	return "", false
}

// ExitText describes how the process ended, for an error or status message.
func (s *ExecStatus) ExitText() string {
	if s.Signal != 0 {
		return fmt.Sprintf("killed by signal %d", s.Signal)
	}
	return fmt.Sprintf("exitCode=%d", s.ExitCode)
}

// Provider abstracts virtualization backend operations for router management.
// Each instance is bound to a specific target router at construction time.
type Provider interface {
	// IsVMRunning checks whether the underlying VM is in a running (non-stopped) state.
	IsVMRunning(ctx context.Context) (bool, error)
	// CheckReady verifies the router is reachable and ready to accept config.
	// KubeVirt/Proxmox: QGA responds to ping, then polls
	// `systemctl show -p SubState vyos-router.service` until it exits and
	// reports substate "exited" — vyos-router is a oneshot unit that runs to
	// completion, so readiness is "has finished", not "is-active/running".
	// vrouter-daemon: no-op (a successful IsVMRunning already implies the
	// agent connection is up and ready).
	CheckReady(ctx context.Context) error
	// ExecScript renders and applies the given VyOS config asynchronously.
	// config is a VyOS config block, commands is a list of configure-mode commands,
	// save controls whether the running config is persisted to disk after commit.
	// Returns a provider-specific handle (e.g. PID) for polling via GetExecStatus.
	ExecScript(ctx context.Context, config, commands string, save bool) (handle int64, err error)
	// GetExecStatus polls the result of a previously started ExecScript call.
	GetExecStatus(ctx context.Context, handle int64) (*ExecStatus, error)
}
