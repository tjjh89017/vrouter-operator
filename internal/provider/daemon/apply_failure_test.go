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
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	controlpb "github.com/tjjh89017/vrouter-daemon/gen/go/controlpb"

	"github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

func setUnavailableRetryDelay(t *testing.T, d time.Duration) {
	t.Helper()
	old := unavailableRetryDelay
	unavailableRetryDelay = d
	t.Cleanup(func() { unavailableRetryDelay = old })
}

// applyOnce dispatches one apply whose ApplyConfig call answers with resp and
// err, and returns the final error of GetExecStatus.
func applyOnce(t *testing.T, resp *controlpb.ApplyConfigResponse, err error) error {
	t.Helper()
	client := &fakeControlServiceClient{
		applyConfigFn: func(context.Context, *controlpb.ApplyConfigRequest) (*controlpb.ApplyConfigResponse, error) {
			return resp, err
		},
	}
	p := &Provider{client: client, agentID: "agent-1", timeoutSeconds: 60}
	pid, execErr := p.ExecScript(context.Background(), "set system host-name test", "", true)
	if execErr != nil {
		t.Fatalf("ExecScript: %v", execErr)
	}
	_, statusErr := waitForExecDone(t, p, pid, 2*time.Second)
	return statusErr
}

// should map each gRPC status of a failed ApplyConfig call, and a response
// that reports no delivery, to a final rejection, a final timeout, or a
// retry.
func TestGetExecStatus_ApplyConfigFailureMapping(t *testing.T) {
	setUnavailableRetryDelay(t, 0)
	notDelivered := &controlpb.ApplyConfigResponse{ErrorMessage: `send apply_config to agent "agent-1": EOF`}
	tests := []struct {
		name string
		resp *controlpb.ApplyConfigResponse
		err  error
		want error
	}{
		{"InvalidArgument", nil, status.Error(codes.InvalidArgument, "agent_id is required"), types.ErrApplyRejected},
		{"FailedPrecondition", nil, status.Error(codes.FailedPrecondition, "x"), types.ErrApplyRejected},
		{"OutOfRange", nil, status.Error(codes.OutOfRange, "x"), types.ErrApplyRejected},
		{"PermissionDenied", nil, status.Error(codes.PermissionDenied, "x"), types.ErrApplyRejected},
		{"Unauthenticated", nil, status.Error(codes.Unauthenticated, "x"), types.ErrApplyRejected},
		{"Unimplemented", nil, status.Error(codes.Unimplemented, "method ApplyConfig not implemented"), types.ErrApplyRejected},
		{"ResourceExhausted", nil, status.Error(codes.ResourceExhausted, "message larger than max"), types.ErrApplyUnconfirmed},
		{"DeadlineExceeded", nil, status.Error(codes.DeadlineExceeded, "apply_config timed out"), types.ErrApplyTimedOut},
		{"Unavailable", nil, status.Error(codes.Unavailable, "connection refused"), types.ErrApplyUnavailable},
		{"NotFound", nil, status.Error(codes.NotFound, `agent "agent-1" not connected`), types.ErrApplyUnavailable},
		{"Internal", nil, status.Error(codes.Internal, "apply_config failed: redis"), types.ErrApplyUnavailable},
		{"Aborted", nil, status.Error(codes.Aborted, "x"), types.ErrApplyUnavailable},
		{"Canceled", nil, status.Error(codes.Canceled, "x"), types.ErrApplyUnavailable},
		{"Unknown", nil, status.Error(codes.Unknown, "x"), types.ErrApplyUnavailable},
		{"DataLoss", nil, status.Error(codes.DataLoss, "x"), types.ErrApplyUnavailable},
		{"AlreadyExists", nil, status.Error(codes.AlreadyExists, "x"), types.ErrApplyUnavailable},
		{"not a gRPC status", nil, errors.New("connection reset by peer"), types.ErrApplyUnavailable},
		{"success false, exit code 0", notDelivered, nil, types.ErrApplyUnconfirmed},
	}
	finals := []error{types.ErrApplyRejected, types.ErrApplyTimedOut, types.ErrApplyUnavailable, types.ErrApplyUnconfirmed}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := applyOnce(t, tt.resp, tt.err)
			for _, sentinel := range finals {
				if errors.Is(err, sentinel) != (sentinel == tt.want) {
					t.Fatalf("error = %v; errors.Is(%v) = %v, want only %v", err, sentinel, sentinel != tt.want, tt.want)
				}
			}
			text := notDelivered.ErrorMessage
			if tt.err != nil {
				text = status.Convert(tt.err).Message()
			}
			if !strings.Contains(err.Error(), text) {
				t.Errorf("error = %q, want the daemon's text %q", err.Error(), text)
			}
			if code := status.Code(tt.err); tt.err != nil && code != codes.Unknown && !strings.Contains(err.Error(), code.String()) {
				t.Errorf("error = %q, want the code %s", err.Error(), code)
			}
		})
	}
}

// should treat a DeadlineExceeded from the operator's own expired context as
// unconfirmed: the daemon did not answer at all, so the agent may have run
// the apply. A DeadlineExceeded that the server returns stays ApplyTimeout.
func TestGetExecStatus_OwnDeadlineIsUnconfirmed(t *testing.T) {
	setUnavailableRetryDelay(t, 0)
	client := &fakeControlServiceClient{
		applyConfigFn: func(ctx context.Context, _ *controlpb.ApplyConfigRequest) (*controlpb.ApplyConfigResponse, error) {
			<-ctx.Done()
			return nil, status.FromContextError(ctx.Err()).Err()
		},
	}
	// timeoutSeconds -10 gives the call a context that expires at once.
	p := &Provider{client: client, agentID: "agent-1", timeoutSeconds: -10}
	pid, err := p.ExecScript(context.Background(), "set system host-name test", "", true)
	if err != nil {
		t.Fatalf("ExecScript: %v", err)
	}
	_, err = waitForExecDone(t, p, pid, 2*time.Second)
	if !errors.Is(err, types.ErrApplyUnconfirmed) || errors.Is(err, types.ErrApplyTimedOut) {
		t.Fatalf("error = %v, want only ErrApplyUnconfirmed", err)
	}
	if !strings.Contains(err.Error(), "DeadlineExceeded") {
		t.Errorf("error = %q, want the gRPC code", err.Error())
	}
}

// should keep a router exit code in the response an exec result: the router
// rejected the configuration, and the controller reads the exit code.
func TestGetExecStatus_RouterRejectionIsExecResult(t *testing.T) {
	resp := &controlpb.ApplyConfigResponse{ExitCode: 1, Stderr: "Commit failed", ErrorMessage: "exit status 1"}
	if err := applyOnce(t, resp, nil); err != nil {
		t.Fatalf("GetExecStatus error = %v, want an exec result with the exit code", err)
	}
}

// should hold a retryable failure back until unavailableRetryDelay after the
// start of the call, so that the controller, which dispatches again as soon
// as it reads the failure, calls the daemon at most once per delay.
func TestGetExecStatus_RetryableFailureIsHeldBack(t *testing.T) {
	for _, tc := range []struct {
		name string
		resp *controlpb.ApplyConfigResponse
		err  error
		want error
	}{
		{"unavailable", nil, status.Error(codes.Unavailable, "connection refused"), types.ErrApplyUnavailable},
		{"unconfirmed", &controlpb.ApplyConfigResponse{ErrorMessage: "context canceled"}, nil, types.ErrApplyUnconfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) { checkHeldBack(t, tc.resp, tc.err, tc.want) })
	}
}

func checkHeldBack(t *testing.T, resp *controlpb.ApplyConfigResponse, applyErr, want error) {
	t.Helper()
	setUnavailableRetryDelay(t, 300*time.Millisecond)
	client := &fakeControlServiceClient{
		applyConfigFn: func(context.Context, *controlpb.ApplyConfigRequest) (*controlpb.ApplyConfigResponse, error) {
			return resp, applyErr
		},
	}
	p := &Provider{client: client, agentID: "agent-1", timeoutSeconds: 60}
	start := time.Now()
	pid, err := p.ExecScript(context.Background(), "set system host-name test", "", true)
	if err != nil {
		t.Fatalf("ExecScript: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	st, err := p.GetExecStatus(context.Background(), pid)
	if err != nil || st.Exited {
		t.Fatalf("GetExecStatus 50ms after the call = %+v, %v; want not exited", st, err)
	}
	_, err = waitForExecDone(t, p, pid, 2*time.Second)
	if !errors.Is(err, want) {
		t.Fatalf("GetExecStatus error = %v, want %v", err, want)
	}
	if held := time.Since(start); held < 300*time.Millisecond {
		t.Errorf("failure reported after %s, want at least 300ms", held)
	}
	if _, err := p.GetExecStatus(context.Background(), pid); !errors.Is(err, types.ErrExecResultLost) {
		t.Errorf("second read = %v, want the result released", err)
	}
}

// should bound the daemon's text in the error, so that a long text cannot
// pass the status message limit.
func TestGetExecStatus_FailureTextIsBounded(t *testing.T) {
	long := strings.Repeat("x", 3*types.MaxEmbeddedText)
	for _, tc := range []struct {
		name string
		resp *controlpb.ApplyConfigResponse
		err  error
	}{
		{"gRPC status", nil, status.Error(codes.InvalidArgument, long)},
		{"not delivered", &controlpb.ApplyConfigResponse{ErrorMessage: long}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setUnavailableRetryDelay(t, 0)
			err := applyOnce(t, tc.resp, tc.err)
			if err == nil || len(err.Error()) > types.MaxEmbeddedText+200 || !strings.Contains(err.Error(), "truncated") {
				t.Fatalf("error of %d bytes, want at most %d with a truncation marker", len(err.Error()), types.MaxEmbeddedText+200)
			}
		})
	}
}
