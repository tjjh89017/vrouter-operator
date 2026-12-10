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

// Package daemon implements the Provider interface via the vrouter-daemon
// ControlService gRPC API.
package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	controlpb "github.com/tjjh89017/vrouter-daemon/gen/go/controlpb"
	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// Package-level connection pool — keyed by server address.
var (
	connMu  sync.Mutex
	connMap = make(map[string]*grpc.ClientConn)
)

// Package-level async exec registry — keyed by fake PID.
var (
	execMap sync.Map // map[int64]*execEntry
	pidSeq  int64    // monotonically increasing fake PID counter
)

type execEntry struct {
	result *types.ExecStatus
	err    error
	done   chan struct{}
	// reportAt is the earliest time GetExecStatus reports the result.
	reportAt time.Time
}

// unavailableRetryDelay is the shortest time from the start of an
// ApplyConfig call to the report of a failure that the controller retries.
// The controller dispatches again as soon as it reads such a failure, and
// its own status write starts that reconcile at once, so this delay is what
// bounds the retry rate: one ApplyConfig call per config every 30 seconds.
var unavailableRetryDelay = 30 * time.Second

// holdBackRetryable delays the report of a failure that the controller
// retries by unavailableRetryDelay from the start of its call.
func holdBackRetryable(entry *execEntry, started time.Time) {
	if errors.Is(entry.err, types.ErrApplyUnavailable) || errors.Is(entry.err, types.ErrApplyUnconfirmed) {
		entry.reportAt = started.Add(unavailableRetryDelay)
	}
}

// classifyApplyError maps the gRPC status of a failed ApplyConfig call to the
// meaning of the failure for the controller. The vrouter-daemon server
// answers InvalidArgument for a request without agent or payload, NotFound
// for an agent that is not connected, Internal for a failure of its Redis
// broker and DeadlineExceeded when the agent sends no result within
// timeoutSeconds. A router that rejects the configuration is not an RPC
// error: the response carries its exit code. callCtx is the context of the
// call.
func classifyApplyError(callCtx context.Context, err error) error {
	text := types.Truncate(err.Error(), types.MaxEmbeddedText)
	if callCtx.Err() != nil {
		// The operator's own deadline passed with no answer at all: the
		// daemon pod was lost during the call, or no pod serves the agent's
		// queue. The agent may have run the apply.
		return fmt.Errorf("%w: ApplyConfig: no answer from vrouter-daemon: %s", types.ErrApplyUnconfirmed, text)
	}
	switch status.Code(err) {
	case codes.InvalidArgument, codes.FailedPrecondition, codes.OutOfRange, codes.PermissionDenied,
		codes.Unauthenticated, codes.Unimplemented:
		// The same request gets the same answer: the request is malformed,
		// not allowed, or the server lacks the method.
		return fmt.Errorf("%w: ApplyConfig: %s", types.ErrApplyRejected, text)
	case codes.ResourceExhausted:
		// ExecScript checks the request size before the call. What is left
		// is a response over the client's 4 MiB receive limit, after the
		// apply ran, or an overloaded proxy.
		return fmt.Errorf("%w: ApplyConfig: %s", types.ErrApplyUnconfirmed, text)
	case codes.DeadlineExceeded:
		// The server's deadline: the agent sent no result within
		// timeoutSeconds and may still run the apply; sending it again
		// could start a second run of a configuration that hangs.
		return fmt.Errorf("%w: ApplyConfig: %s", types.ErrApplyTimedOut, text)
	default:
		// Unavailable, NotFound, Internal, Aborted, Canceled, Unknown and the
		// rest: the daemon, its broker, the agent connection or the network
		// failed, not the configuration.
		return fmt.Errorf("%w: ApplyConfig: %s", types.ErrApplyUnavailable, text)
	}
}

// Provider implements types.Provider via the vrouter-daemon ControlService.
type Provider struct {
	client         controlpb.ControlServiceClient
	agentID        string
	timeoutSeconds int32
}

// New creates a daemon Provider that connects to the ControlService at cfg.Address.
func New(cfg *vrouterv1.DaemonConfig) (*Provider, error) {
	conn, err := getConn(cfg.Address)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", cfg.Address, err)
	}
	timeout := cfg.TimeoutSeconds
	if timeout == 0 {
		timeout = 60
	}
	return &Provider{
		client:         controlpb.NewControlServiceClient(conn),
		agentID:        cfg.AgentID,
		timeoutSeconds: timeout,
	}, nil
}

// getConn returns a cached gRPC connection for the given address, creating one
// if it doesn't exist yet.
func getConn(addr string) (*grpc.ClientConn, error) {
	connMu.Lock()
	defer connMu.Unlock()
	if conn, ok := connMap[addr]; ok {
		return conn, nil
	}
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}
	connMap[addr] = conn
	return conn, nil
}

// IsVMRunning returns true if the agent is currently connected to the daemon.
// A disconnected agent means the router is unreachable (VM stopped or agent not started).
func (p *Provider) IsVMRunning(ctx context.Context) (bool, error) {
	resp, err := p.client.IsConnected(ctx, &controlpb.IsConnectedRequest{AgentId: p.agentID})
	if err != nil {
		return false, fmt.Errorf("IsConnected: %w", err)
	}
	return resp.Connected, nil
}

// CheckReady is a no-op for the daemon provider: if the agent passed IsVMRunning,
// it is already connected and ready to receive config.
func (p *Provider) CheckReady(_ context.Context) error {
	return nil
}

// configPayload is the JSON body expected by the daemon dispatcher.
type configPayload struct {
	Config   string `json:"config,omitempty"`
	Commands string `json:"commands,omitempty"`
}

// maxPayloadBytes bounds the JSON config payload of ApplyConfig: the
// vrouter-daemon server and agent keep the 4 MiB default gRPC receive limit
// (grpc-go defaultServerMaxReceiveMessageSize), and 1 KiB stays for the other
// fields of the request and of the message to the agent. See issue #70.
const maxPayloadBytes = 4<<20 - 1<<10

// ExecScript submits the raw VyOS config to the daemon via ApplyConfig in a
// background goroutine and returns a fake handle for polling via GetExecStatus.
// The daemon agent renders and executes the vbash script internally.
func (p *Provider) ExecScript(_ context.Context, config, commands string, _ bool) (int64, error) {
	payload, err := json.Marshal(configPayload{Config: config, Commands: commands})
	if err != nil {
		return 0, fmt.Errorf("marshal config payload: %w", err)
	}
	if len(payload) > maxPayloadBytes {
		return 0, &types.ScriptTooLargeError{
			Provider: "vrouter-daemon",
			Payload:  "config payload",
			Reason:   "default gRPC receive limit of the vrouter-daemon server and agent",
			Size:     len(payload),
			Limit:    maxPayloadBytes,
			Unit:     "bytes",
		}
	}

	handle := atomic.AddInt64(&pidSeq, 1)
	entry := &execEntry{done: make(chan struct{})}
	execMap.Store(handle, entry)

	client := p.client
	agentID := p.agentID
	timeoutSec := p.timeoutSeconds

	go func() {
		defer close(entry.done)

		// Use a fresh context with a generous deadline so the background call
		// outlives the reconcile loop that started it.
		ctx, cancel := context.WithTimeout(
			context.Background(),
			time.Duration(timeoutSec+10)*time.Second,
		)
		defer cancel()

		started := time.Now()
		resp, err := client.ApplyConfig(ctx, &controlpb.ApplyConfigRequest{
			AgentId:        agentID,
			ConfigPayload:  payload,
			TimeoutSeconds: timeoutSec,
		})
		if err == nil && !resp.Success && resp.ExitCode == 0 {
			// The agent sets success whenever its apply exits 0. The server
			// answers success false with exit code 0 when it got no ack from
			// the agent: it could not send the configuration, or the agent
			// stream ended, which can happen after the agent ran the apply.
			err = fmt.Errorf("%w: ApplyConfig: vrouter-daemon reported no result from agent %q: %s",
				types.ErrApplyUnconfirmed, agentID, types.Truncate(resp.ErrorMessage, types.MaxEmbeddedText))
		} else if err != nil {
			err = classifyApplyError(ctx, err)
		}
		if err != nil {
			entry.err = err
			holdBackRetryable(entry, started)
			return
		}

		exitCode := int(resp.ExitCode)
		stderr := resp.Stderr
		if resp.ErrorMessage != "" {
			stderr = resp.ErrorMessage
			if resp.Stderr != "" {
				stderr += "\n" + resp.Stderr
			}
		}
		entry.result = &types.ExecStatus{
			Exited:   true,
			ExitCode: exitCode,
			Stdout:   resp.Stdout,
			Stderr:   stderr,
		}
	}()

	return handle, nil
}

// GetExecStatus checks whether the background ApplyConfig call has completed.
// Returns {Exited: false} while still running, or while a retryable failure
// waits for unavailableRetryDelay, then the final result or error once.
func (p *Provider) GetExecStatus(_ context.Context, pid int64) (*types.ExecStatus, error) {
	v, ok := execMap.Load(pid)
	if !ok {
		return nil, fmt.Errorf("no pending exec for pid %d (operator may have restarted): %w", pid, types.ErrExecResultLost)
	}
	entry := v.(*execEntry)

	select {
	case <-entry.done:
		if time.Now().Before(entry.reportAt) {
			return &types.ExecStatus{Exited: false}, nil
		}
		execMap.Delete(pid)
		if entry.err != nil {
			return nil, entry.err
		}
		return entry.result, nil
	default:
		return &types.ExecStatus{Exited: false}, nil
	}
}
