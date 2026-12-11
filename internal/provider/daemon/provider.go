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
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	controlpb "github.com/tjjh89017/vrouter-daemon/gen/go/controlpb"
	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider/endpoint"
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
	// pidSeq is the last fake PID given out. It starts at a random value, so
	// a PID that an earlier operator process stored in a status does not name
	// an entry of this process.
	pidSeq = randomPIDStart()
)

// The random start of pidSeq is at least 2^32, above the PIDs 1, 2, 3, ...
// that operator versions with a counter from zero gave out, and below
// 2^32 + 2^51. So a process can give out 2^52 PIDs before one passes 2^53,
// the largest integer that a JSON number read as a float64 carries without
// loss; status.execPID is read by such clients too.
const (
	pidStartMin  = 1 << 32
	pidStartBits = 51
)

// randomPIDStart returns a random start for pidSeq.
func randomPIDStart() int64 {
	var b [8]byte
	// crypto/rand.Read never returns an error: it ends the program instead.
	_, _ = rand.Read(b[:])
	return pidStartMin + int64(binary.BigEndian.Uint64(b[:])>>(64-pidStartBits))
}

type execEntry struct {
	// agentID and address name the target that the apply went to. Only a
	// Provider for the same target reads the result.
	agentID string
	address string
	result  *types.ExecStatus
	err     error
	// doneAt is the time the call ended. It is written before done is
	// closed and read only after.
	doneAt time.Time
	done   chan struct{}
}

// doneEntryTTL is how long the result of an ended apply waits for its poll.
// The controller polls an apply every 3 seconds and gives up on it 5 minutes
// after the dispatch, but a failed IsVMRunning call before the poll delays
// the next reconcile by the controller's rate limiter, up to 1000 seconds.
// A result that waited longer than all of these is never read: its config
// was deleted, its pid dropped, or the record of the dispatch lost. Without
// a bound such results, each with up to 4 MiB of output, stay for the life
// of the process.
const doneEntryTTL = 30 * time.Minute

// sweepDoneEntries removes the entries whose call ended more than
// doneEntryTTL before now. ExecScript and GetExecStatus call it, so no
// goroutine waits for the time of each entry.
func sweepDoneEntries(now time.Time) {
	execMap.Range(func(pid, v any) bool {
		entry := v.(*execEntry)
		select {
		case <-entry.done:
			if now.Sub(entry.doneAt) > doneEntryTTL {
				execMap.CompareAndDelete(pid, entry)
			}
		default:
		}
		return true
	})
}

// classifyApplyError maps the gRPC status of a failed ApplyConfig call to the
// meaning of the failure for the controller. The vrouter-daemon server
// answers InvalidArgument for a request without agent or payload, NotFound
// for an agent that is not connected, Internal for a failure of its Redis
// broker and DeadlineExceeded when the agent sends no result within
// timeoutSeconds, 10 s before the deadline of the call. A router that rejects the configuration is not an RPC
// error: the response carries its exit code. callCtx is the context of the
// call.
func classifyApplyError(callCtx context.Context, err error) error {
	text := types.Truncate(err.Error(), types.MaxEmbeddedText)
	if callCtx.Err() != nil {
		// The operator's own deadline passed with no answer at all. The
		// server answers DeadlineExceeded 10 s before this deadline, and a
		// lost daemon pod closes the connection, which gives Unavailable; so
		// this is a network path that dropped the call without a reset. The
		// agent may have run the apply.
		return fmt.Errorf("%w: ApplyConfig: no answer from vrouter-daemon: %s", types.ErrApplyUnconfirmed, text)
	}
	switch status.Code(err) {
	case codes.InvalidArgument, codes.FailedPrecondition, codes.OutOfRange, codes.PermissionDenied,
		codes.Unauthenticated, codes.Unimplemented:
		// The same request gets the same answer: the request is malformed,
		// not allowed, or the server lacks the method.
		return fmt.Errorf("%w: ApplyConfig: %s", types.ErrApplyRejected, text)
	case codes.ResourceExhausted, codes.DeadlineExceeded:
		// ResourceExhausted: ExecScript checks the request size before the
		// call. What is left is a response over the client's 4 MiB receive
		// limit, after the apply ran, or an overloaded proxy.
		// DeadlineExceeded: the agent sent no result within timeoutSeconds.
		// The server then removes the request from the agent's queue, so a
		// request still queued never runs, but an agent that already took
		// it may have run it, or may still run it. The server cannot tell
		// these apart, so neither can the operator.
		return fmt.Errorf("%w: ApplyConfig: %s", types.ErrApplyUnconfirmed, text)
	default:
		// Unavailable, NotFound, Internal, Aborted, Canceled, Unknown and the
		// rest: the daemon, its broker, the agent connection or the network
		// failed, not the configuration.
		return fmt.Errorf("%w: ApplyConfig: %s", types.ErrApplyUnavailable, text)
	}
}

// isConnectedTimeout bounds one IsConnected call. The server answers it from
// its own table of agent streams, at once; a call without an answer in this
// time is a daemon that does not answer. Without a bound the call waits as
// long as the reconcile, and a silent address holds the reconcile worker.
const isConnectedTimeout = 5 * time.Second

// Provider implements types.Provider via the vrouter-daemon ControlService.
type Provider struct {
	client         controlpb.ControlServiceClient
	address        string
	agentID        string
	timeoutSeconds int32
	// now returns the current time; nil means time.Now.
	now func() time.Time
	// endpoints holds the daemon addresses that did not answer; nil sends
	// every call. endpointKey is the key of this daemon in it.
	endpoints   *endpoint.Registry
	endpointKey string
	// connectedTimeout bounds IsConnected; tests shorten it.
	connectedTimeout time.Duration
	// noEndpointProbes keeps IsConnected from probing a held address.
	noEndpointProbes bool
}

// WithoutEndpointProbes makes p never probe a held daemon address: after the
// hold, IsVMRunning still fails at once until a caller that probes gets an
// answer from the address. It returns p.
func (p *Provider) WithoutEndpointProbes() *Provider {
	p.noEndpointProbes = true
	return p
}

func (p *Provider) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// New creates a daemon Provider that connects to the ControlService at
// cfg.Address. While the address is held in endpoints, IsVMRunning fails at
// once with an *endpoint.UnreachableError; endpoints may be nil.
func New(cfg *vrouterv1.DaemonConfig, endpoints *endpoint.Registry) (*Provider, error) {
	conn, err := getConn(cfg.Address)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", cfg.Address, err)
	}
	timeout := cfg.TimeoutSeconds
	if timeout == 0 {
		timeout = 60
	}
	return &Provider{
		client:           controlpb.NewControlServiceClient(conn),
		address:          cfg.Address,
		agentID:          cfg.AgentID,
		timeoutSeconds:   timeout,
		endpoints:        endpoints,
		endpointKey:      "grpc://" + cfg.Address,
		connectedTimeout: isConnectedTimeout,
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
//
// IsConnected is the call that finds a daemon that does not answer: a refused
// or silent address, or a server that does not answer within
// isConnectedTimeout, holds the address in the endpoint state, and the error
// is an *endpoint.UnreachableError. Any answer of the server, an error status
// too, is an answer and keeps its error.
func (p *Provider) IsVMRunning(ctx context.Context) (bool, error) {
	gateCtx := ctx
	if p.noEndpointProbes {
		gateCtx = endpoint.WithoutProbes(ctx)
	}
	attempt, err := p.endpoints.Begin(gateCtx, p.endpointKey)
	if err != nil {
		return false, fmt.Errorf("IsConnected: %w", err)
	}
	// A caller deadline before the own timeout ends the call first. The
	// server sees the same deadline in the grpc-timeout header and can end
	// the stream a moment before the caller's context reports it.
	ownDeadline := time.Now().Add(p.connectedTimeout)
	callerDeadline, ok := ctx.Deadline()
	callerFirst := ok && callerDeadline.Before(ownDeadline)
	callCtx, cancel := context.WithDeadline(ctx, ownDeadline)
	defer cancel()
	resp, err := p.client.IsConnected(callCtx, &controlpb.IsConnectedRequest{AgentId: p.agentID})
	outcome := isConnectedOutcome(ctx, callerFirst, err)
	if outcome == endpoint.Failed && status.Code(err) == codes.DeadlineExceeded {
		err = &endpoint.TimeoutError{After: p.connectedTimeout, Err: err}
	}
	if err = attempt.End(ctx, outcome, err); err != nil {
		return false, fmt.Errorf("IsConnected: %w", err)
	}
	return resp.Connected, nil
}

// isConnectedOutcome classifies one IsConnected call that the caller started
// with ctx; callerFirst is set when the caller's deadline comes before the
// own timeout of the call. A caller whose own context ended learns nothing.
// Unavailable is a connection that could not be made, and DeadlineExceeded
// a call without an answer; both are a daemon that does not answer. An
// Unavailable status of a connection that the server closed or reset is
// Unknown: the address is alive at the TCP level, and the call cost no
// wait. Every other status is an answer of the server.
func isConnectedOutcome(ctx context.Context, callerFirst bool, err error) endpoint.Outcome {
	if err == nil {
		return endpoint.Reached
	}
	if ctx.Err() != nil {
		return endpoint.Unknown
	}
	switch status.Code(err) {
	case codes.DeadlineExceeded:
		// The server sees the caller's deadline in the grpc-timeout header
		// and can end the stream a moment before the caller's context
		// reports it.
		if callerFirst {
			return endpoint.Unknown
		}
		return endpoint.Failed
	case codes.Unavailable:
		if streamClosedByPeer(status.Convert(err).Message()) {
			return endpoint.Unknown
		}
		return endpoint.Failed
	case codes.Canceled:
		return endpoint.Unknown
	}
	return endpoint.Reached
}

// streamClosedByPeer reports whether the message of an Unavailable status
// tells of a connection that was set up and then closed or reset by the
// server. gRPC reports a failed dial with the dial error in the message.
func streamClosedByPeer(msg string) bool {
	if strings.Contains(msg, "while dialing") {
		return false
	}
	for _, s := range []string{"EOF", "connection reset", "broken pipe", "transport is closing", "error reading from server"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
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

// agentConfigDelimiter is the fixed here-document delimiter of the apply
// script of the vrouter-daemon agent v0.1.0, which writes the config as
//
//	load /dev/stdin <<'VYOS_CONFIG_EOF'
//	<config>
//	VYOS_CONFIG_EOF
//
// and its commands as plain lines of the script after it.
const agentConfigDelimiter = "VYOS_CONFIG_EOF"

// agentHeredocEnd returns the number, from 1, of the first line of config
// that ends the agent's here-document early, or 0. bash ends it at a line
// that equals the delimiter once its NUL bytes are dropped, as bash drops
// every NUL byte of a script it reads. The delimiter is quoted and has no
// "<<-", so a leading tab, a space or a carriage return keeps a line from
// matching. The agent writes a newline after the config, so a last line
// without a newline counts as well.
func agentHeredocEnd(config string) int {
	n := 0
	for line := range strings.SplitSeq(config, "\n") {
		n++
		if strings.ReplaceAll(line, "\x00", "") == agentConfigDelimiter {
			return n
		}
	}
	return 0
}

// ExecScript submits the raw VyOS config to the daemon via ApplyConfig in a
// background goroutine and returns a fake handle for polling via GetExecStatus.
// The daemon agent renders and executes the vbash script internally.
//
// A config with a line that ends the agent's here-document is not sent: the
// agent would run the lines after it as shell commands, as root on the
// router. Its handle gives ErrApplyRejected, a final failure.
//
// The save argument is not used: the agent always ends its apply script with
// save, and ApplyConfig has no field for it, so save false has no effect.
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

	sweepDoneEntries(p.clock())
	handle := atomic.AddInt64(&pidSeq, 1)
	entry := &execEntry{agentID: p.agentID, address: p.address, done: make(chan struct{})}
	execMap.Store(handle, entry)

	if line := agentHeredocEnd(config); line > 0 {
		entry.err = fmt.Errorf("%w: line %d of the config is the delimiter %s that ends the here-document of the "+
			"vrouter-daemon agent's apply script, so the agent would run the lines after it as shell commands; "+
			"the config was not sent", types.ErrApplyRejected, line, agentConfigDelimiter)
		entry.doneAt = p.clock()
		close(entry.done)
		return handle, nil
	}

	client := p.client
	agentID := p.agentID
	timeoutSec := p.timeoutSeconds

	go func() {
		defer func() {
			entry.doneAt = p.clock()
			close(entry.done)
		}()

		// Use a fresh context with a generous deadline so the background call
		// outlives the reconcile loop that started it. The sum is taken in
		// time.Duration: in int32 a timeoutSeconds near its maximum wraps to
		// a deadline in the past.
		ctx, cancel := context.WithTimeout(
			context.Background(),
			time.Duration(timeoutSec)*time.Second+10*time.Second,
		)
		defer cancel()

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
// Returns {Exited: false} while still running, then the final result or
// error once. A pid that this process did not give out, or gave out for an
// apply to another agent or daemon address, is a lost result; the entry of
// the other target stays for its own poll. A result that no poll read within
// doneEntryTTL after the call ended is lost too.
func (p *Provider) GetExecStatus(_ context.Context, pid int64) (*types.ExecStatus, error) {
	sweepDoneEntries(p.clock())
	v, ok := execMap.Load(pid)
	if !ok {
		return nil, fmt.Errorf("no pending exec for pid %d (operator may have restarted): %w", pid, types.ErrExecResultLost)
	}
	entry := v.(*execEntry)
	if entry.agentID != p.agentID || entry.address != p.address {
		return nil, fmt.Errorf("exec pid %d belongs to an apply to another agent (operator may have restarted): %w",
			pid, types.ErrExecResultLost)
	}

	select {
	case <-entry.done:
		execMap.Delete(pid)
		if entry.err != nil {
			return nil, entry.err
		}
		return entry.result, nil
	default:
		return &types.ExecStatus{Exited: false}, nil
	}
}
