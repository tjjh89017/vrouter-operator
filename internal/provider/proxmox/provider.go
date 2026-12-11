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

// Package proxmox provides a Proxmox VE provider that uses the Proxmox REST
// API to execute QEMU Guest Agent commands on a target VM.
package proxmox

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider/endpoint"
	"github.com/tjjh89017/vrouter-operator/internal/provider/flavor"
	"github.com/tjjh89017/vrouter-operator/internal/provider/qga"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// errVMNotFound indicates a live /cluster/resources lookup did not find the
// VM's VMID at all — i.e. the VM has been destroyed, not merely stopped.
// IsVMRunning treats this as "not running" rather than propagating an error,
// so a destroyed VM is reported the same clean way as one Proxmox reports as
// stopped via a 404 on /status/current. Other operations (CheckReady,
// ExecScript, GetExecStatus) still need a live node to act on and correctly
// surface this as an error.
var errVMNotFound = errors.New("VMID not found in cluster")

// Provider implements provider.Provider for Proxmox VE via the REST API + QGA.
type Provider struct {
	httpClient  *http.Client
	endpoints   []string
	tokenID     string
	tokenSecret string
	vmid        int
	cachedNode  string
	// noEndpointProbes keeps the requests from probing a held endpoint.
	noEndpointProbes bool
	// transferTimeout bounds the requests of one apply transfer in parts.
	// Zero means qga.TransferTimeout.
	transferTimeout time.Duration
	// pollInterval is the wait between two status reads of a short guest
	// command. Zero means qga.CapturePollInterval.
	pollInterval time.Duration
}

// New creates a Proxmox provider bound to the given VM.
// It reads API credentials from the Kubernetes Secret named by cluster.Spec.CredentialsRef.
// cachedNode is the pre-resolved node from VRouterTarget.Status.ProxmoxNode; pass "" to
// force a live lookup via /cluster/resources on the first operation.
// httpClient sends the API requests; nil means the shared client for the
// cluster's insecureSkipTLSVerify, without an endpoint gate.
func New(ctx context.Context, cfg *vrouterv1.ProxmoxConfig, cluster *vrouterv1.ProxmoxCluster, cachedNode string,
	cl client.Client, httpClient *http.Client) (*Provider, error) {
	secret := &corev1.Secret{}
	secretNS := cluster.Namespace
	if err := cl.Get(ctx, k8stypes.NamespacedName{Name: cluster.Spec.CredentialsRef.Name, Namespace: secretNS}, secret); err != nil {
		return nil, fmt.Errorf("read credentials secret %q: %w", cluster.Spec.CredentialsRef.Name, err)
	}
	tokenID := strings.TrimSpace(string(secret.Data["api-token-id"]))
	tokenSecret := strings.TrimSpace(string(secret.Data["api-token-secret"]))
	if tokenID == "" || tokenSecret == "" {
		return nil, fmt.Errorf("secret %q must contain api-token-id and api-token-secret keys", cluster.Spec.CredentialsRef.Name)
	}

	if httpClient == nil {
		httpClient = HTTPClient(cluster.Spec.InsecureSkipTLSVerify)
	}
	endpoints := make([]string, len(cluster.Spec.Endpoints))
	for i, e := range cluster.Spec.Endpoints {
		endpoints[i] = strings.TrimRight(e, "/")
	}
	return &Provider{
		httpClient:  httpClient,
		endpoints:   endpoints,
		tokenID:     tokenID,
		tokenSecret: tokenSecret,
		vmid:        cfg.VMID,
		cachedNode:  cachedNode,
	}, nil
}

// authHeader returns the Proxmox API token authorization header value.
func (p *Provider) authHeader() string {
	return fmt.Sprintf("PVEAPIToken=%s=%s", p.tokenID, p.tokenSecret)
}

// sendRule says whether a request may reach the guest more than once.
type sendRule int

const (
	// sendOnce is a request with an effect on the guest that must not run
	// twice: the start of the apply script, and a file write that the start
	// reads. Once such a request reached an endpoint, it can have run even
	// when its answer was lost; every endpoint reaches the same guest.
	sendOnce sendRule = iota
	// safeToRepeat is a request that has no effect on the guest, or one
	// that a second run leaves the same: a GET, the agent ping, a command
	// that only reads, and the removal of files that no run uses.
	safeToRepeat
)

// tryDo sends method+path+payload to each endpoint in order, stopping at the
// first endpoint that responds (even with an HTTP error), and returns its
// answer. A request that is safeToRepeat goes to the next endpoint
// after any network error, and the transport may send it again on a new
// connection when the server closed a kept-alive one. A sendOnce request
// goes to the next endpoint only when it got no connection to the current
// one: the dial failed, or the gate of the client held the endpoint. When
// every endpoint failed, the error is endpoint.Combine of their errors.
func (p *Provider) tryDo(ctx context.Context, method, path string, payload []byte, rule sendRule) (answer, error) {
	if p.noEndpointProbes {
		ctx = endpoint.WithoutProbes(ctx)
	}
	var errs []error
	for _, ep := range p.endpoints {
		var body io.Reader
		if payload != nil {
			body = bytes.NewReader(payload)
		}
		var connected atomic.Bool
		traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
		})
		req, err := http.NewRequestWithContext(traced, method, ep+path, body)
		if err != nil {
			return answer{}, err
		}
		req.Header.Set("Authorization", p.authHeader())
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if rule == safeToRepeat {
			MarkRepeatable(req)
		}

		resp, err := p.httpClient.Do(req)
		if err == nil {
			var respBody []byte
			respBody, err = io.ReadAll(answerBody(resp))
			_ = resp.Body.Close()
			if err == nil {
				return answer{body: respBody, status: resp.StatusCode, reason: reasonPhrase(resp)}, nil
			}
		}
		errs = append(errs, err)
		if rule == sendOnce && connected.Load() {
			return answer{}, fmt.Errorf("%s %s may have run on %s, not sent to another endpoint: %w", method, path, ep, err)
		}
	}
	return answer{}, fmt.Errorf("all endpoints failed: %w", endpoint.Combine(errs))
}

// maxErrorBody bounds the bytes read from the body of an answer that is not
// 2xx. A PVE error answer is a JSON object with one message line and at most
// one text per invalid parameter, far below this bound, so such an answer is
// read whole and its JSON stays valid. A proxy in front of PVE can send any
// body, even one that never ends; an error keeps only
// providertypes.MaxEmbeddedText of it.
const maxErrorBody = 64 << 10

// answerBody returns the body of resp to read: the whole body of a 2xx
// answer, and at most maxErrorBody bytes of any other answer.
func answerBody(resp *http.Response) io.Reader {
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return io.LimitReader(resp.Body, maxErrorBody)
	}
	return resp.Body
}

// answer is an HTTP answer of the PVE API.
type answer struct {
	body   []byte
	status int
	// reason is the reason phrase of the status line. PVE puts the message
	// of a failed API call there, and newer releases also into the "message"
	// field of the JSON body.
	reason string
}

// ok reports whether the status of a is 2xx.
func (a answer) ok() bool {
	return a.status >= 200 && a.status < 300
}

// reasonPhrase returns the reason phrase of the status line of resp.
func reasonPhrase(resp *http.Response) string {
	return strings.TrimSpace(strings.TrimPrefix(resp.Status, strconv.Itoa(resp.StatusCode)))
}

// apiError is an answer of the PVE API with a status that is not 2xx.
type apiError struct {
	answer
}

func (e *apiError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.status,
		providertypes.Truncate(string(bytes.TrimSpace(e.body)), providertypes.MaxEmbeddedText))
}

// messages returns the error messages that the answer carries: the reason
// phrase and the "message" field of a JSON body, each without the space
// around it.
func (e *apiError) messages() []string {
	msgs := []string{e.reason}
	var body struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(e.body, &body) == nil && body.Message != "" {
		msgs = append(msgs, strings.TrimSpace(body.Message))
	}
	return msgs
}

// MarkRepeatable lets the Go transport send req again on a new connection
// when the server closed a kept-alive connection before it answered. The
// transport does this for a GET on its own, and for any other method only
// when the request has an Idempotency-Key header; a nil value marks the
// request and sends no header.
func MarkRepeatable(req *http.Request) {
	req.Header["Idempotency-Key"] = nil
}

// WithoutEndpointProbes makes p never probe a held endpoint: after the hold,
// a request to it still fails at once until a caller that probes gets an
// answer from it. It returns p.
func (p *Provider) WithoutEndpointProbes() *Provider {
	p.noEndpointProbes = true
	return p
}

// get is a convenience wrapper around tryDo for GET requests.
// Non-2xx responses are returned as errors.
func (p *Provider) get(ctx context.Context, path string) ([]byte, error) {
	a, err := p.tryDo(ctx, http.MethodGet, path, nil, safeToRepeat)
	if err != nil {
		return nil, err
	}
	if !a.ok() {
		return nil, &apiError{a}
	}
	return a.body, nil
}

// post is a convenience wrapper around tryDo for POST requests.
// Non-2xx responses are returned as errors.
func (p *Provider) post(ctx context.Context, path string, payload []byte, rule sendRule) ([]byte, error) {
	a, err := p.tryDo(ctx, http.MethodPost, path, payload, rule)
	if err != nil {
		return nil, err
	}
	if !a.ok() {
		return nil, &apiError{a}
	}
	return a.body, nil
}

// resolveNode discovers which Proxmox node hosts the VM.
// If cachedNode is set it is returned immediately without an API call.
func (p *Provider) resolveNode(ctx context.Context) (string, error) {
	if p.cachedNode != "" {
		return p.cachedNode, nil
	}
	body, err := p.get(ctx, "/api2/json/cluster/resources?type=vm")
	if err != nil {
		return "", fmt.Errorf("cluster resources: %w", err)
	}
	var result struct {
		Data []struct {
			VMID int    `json:"vmid"`
			Node string `json:"node"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("cluster resources decode: %w", err)
	}
	for _, vm := range result.Data {
		if vm.VMID == p.vmid {
			return vm.Node, nil
		}
	}
	return "", fmt.Errorf("VMID %d not found in cluster: %w", p.vmid, errVMNotFound)
}

// IsVMRunning returns true if the VM is in running state.
func (p *Provider) IsVMRunning(ctx context.Context) (bool, error) {
	node, err := p.resolveNode(ctx)
	if err != nil {
		if errors.Is(err, errVMNotFound) {
			// The VM has been destroyed (its VMID is absent from a live
			// cluster resources lookup, e.g. after ProxmoxClusterController
			// clears a stale status.proxmoxNode for a VMID it no longer sees).
			// Report this the same way as a stopped VM instead of surfacing
			// an error, so callers (VRouterTargetReconciler,
			// VRouterConfigReconciler) take the clean "not running" path
			// instead of looping on a reconcile error.
			return false, nil
		}
		return false, err
	}

	path := fmt.Sprintf("/api2/json/nodes/%s/qemu/%d/status/current", node, p.vmid)
	a, err := p.tryDo(ctx, http.MethodGet, path, nil, safeToRepeat)
	if err != nil {
		return false, fmt.Errorf("VM status: %w", err)
	}
	if a.status == http.StatusNotFound {
		return false, nil
	}
	if !a.ok() {
		return false, fmt.Errorf("VM status: %w", &apiError{a})
	}

	var result struct {
		Data struct {
			Status string `json:"status"`
		} `json:"data"`
	}
	if err := json.Unmarshal(a.body, &result); err != nil {
		return false, fmt.Errorf("VM status decode: %w", err)
	}
	return result.Data.Status == "running", nil
}

// defaultFlavorID names the flavor whose router service unit the readiness
// check used before it detected the flavor. A guest whose flavor is not
// detected is checked with that unit, so that an upgrade of the operator
// does not make a router that was ready not ready; the flavor detection
// has not run against a real Proxmox VE host.
const defaultFlavorID = "vyos"

// CheckReady checks that the guest agent answers, detects the guest OS
// flavor and waits for the router service unit of that flavor to finish
// (qga.CheckReadyOrDefault, with the flavor of defaultFlavorID).
func (p *Provider) CheckReady(ctx context.Context) error {
	node, err := p.resolveNode(ctx)
	if err != nil {
		return err
	}
	def, err := flavor.ByID(defaultFlavorID)
	if err != nil {
		return err
	}
	return qga.CheckReadyOrDefault(ctx, guest{p: p, node: node}, p.pollInterval, def)
}

// guest is the guest agent of the VM of p on node, reached through the
// agent endpoints of the PVE API.
type guest struct {
	p    *Provider
	node string
}

func (g guest) Ping(ctx context.Context) error {
	return g.p.agentPing(ctx, g.node)
}

// StartCapture starts argv through agent/exec, which always captures the
// output. The commands of the readiness check only read, so the request is
// safe to repeat.
func (g guest) StartCapture(ctx context.Context, argv []string) (int64, error) {
	return g.p.agentExec(ctx, g.node, safeToRepeat, argv)
}

func (g guest) ExecStatus(ctx context.Context, pid int64) (*providertypes.ExecStatus, error) {
	return g.p.agentExecStatus(ctx, g.node, pid)
}

const (
	// maxFileWriteContent is the maxLength, in characters, of the content
	// parameter of POST .../agent/file-write (qemu-server
	// PVE/API2/Qemu/Agent.pm). See issue #70.
	maxFileWriteContent = 61440
	// maxPostBody is the POST body limit of the PVE API daemon
	// ($limit_max_post in libpve-http-server-perl before 5.2.1; 512 KiB from
	// 5.2.1). JSON escaping can push a body past it before the content limit.
	maxPostBody = 64 << 10
	// partBytes is the part of a transfer in parts that one
	// agent/file-write carries. The content goes base64 encoded with
	// encode=0, and 46080 bytes are exactly maxFileWriteContent base64
	// characters, which leave the body below maxPostBody whatever the data.
	partBytes = maxFileWriteContent / 4 * 3
)

// checkFileWriteSize returns a *ScriptTooLargeError when PVE would refuse the
// agent/file-write request for content with body payload.
func checkFileWriteSize(content, payload []byte) error {
	if n := utf8.RuneCount(content); n > maxFileWriteContent {
		return &providertypes.ScriptTooLargeError{
			Provider: "Proxmox",
			Payload:  "rendered apply script",
			Reason:   "maxLength of the agent/file-write content parameter",
			Size:     n,
			Limit:    maxFileWriteContent,
			Unit:     "characters",
		}
	}
	if len(payload) > maxPostBody {
		return &providertypes.ScriptTooLargeError{
			Provider: "Proxmox",
			Payload:  "agent/file-write request body",
			Reason:   "POST body limit of the PVE API before libpve-http-server-perl 5.2.1",
			Size:     len(payload),
			Limit:    maxPostBody,
			Unit:     "bytes",
		}
	}
	return nil
}

// ExecScript renders the vbash apply script, writes it to a new router file
// for this call only via the Proxmox agent file-write endpoint, and executes
// it asynchronously via agent exec.
// Returns the PID for polling via GetExecStatus.
//
// A script that one agent/file-write carries takes this single call, the
// same requests and the same file handling as before transfers in parts
// existed. Only a larger script, which that call refuses, goes through
// execScriptInParts. The two paths exist because the part path (encode=0,
// several part files, the start command) has not run against a real Proxmox
// VE host: a wrong assumption there must not break the scripts that fit in
// one call.
func (p *Provider) ExecScript(ctx context.Context, config, commands string, save bool) (int64, error) {
	content, err := qga.RenderScript(config, commands, save)
	if err != nil {
		return 0, fmt.Errorf("render script: %w", err)
	}
	scriptPath, err := qga.NewScriptPath()
	if err != nil {
		return 0, err
	}
	payload, err := fileWritePayload(scriptPath, content)
	if err != nil {
		return 0, err
	}
	if err := checkFileWriteSize(content, payload); err != nil {
		return p.execScriptInParts(ctx, config, commands, save)
	}

	node, err := p.resolveNode(ctx)
	if err != nil {
		return 0, err
	}
	if err := p.agentFileWrite(ctx, node, payload); err != nil {
		p.removeScript(ctx, node, scriptPath)
		return 0, err
	}
	pid, err := p.agentExec(ctx, node, sendOnce, []string{"/bin/vbash", scriptPath})
	if err != nil {
		p.removeScript(ctx, node, scriptPath)
		return 0, err
	}
	return pid, nil
}

// removeScript removes a script file that no run will start, best effort.
// The stale-file sweep of a later apply script removes it if this fails.
func (p *Provider) removeScript(ctx context.Context, node, scriptPath string) {
	_, _ = p.agentExec(ctx, node, safeToRepeat, []string{"/bin/rm", "-f", "--", scriptPath})
}

// execScriptInParts renders the apply script for a transfer in parts,
// writes it compressed to new part files for this call only, one
// agent/file-write per part, and starts it via agent exec with the start
// command that rebuilds and checks the script before it runs it. It returns
// a *ScriptTooLargeError above qga.MaxScriptBytes before any request.
func (p *Provider) execScriptInParts(ctx context.Context, config, commands string, save bool) (int64, error) {
	content, err := qga.RenderTransferScript(config, commands, save)
	if err != nil {
		return 0, fmt.Errorf("render script: %w", err)
	}
	tr, err := qga.NewTransfer("Proxmox", content)
	if err != nil {
		return 0, err
	}
	tctx, cancel := context.WithTimeout(ctx, cmp.Or(p.transferTimeout, qga.TransferTimeout))
	defer cancel()

	node, err := p.resolveNode(tctx)
	if err != nil {
		return 0, qga.TransferError(tctx, err)
	}
	chunks := tr.Chunks(partBytes)
	parts := make([]string, 0, len(chunks))
	for i, chunk := range chunks {
		parts = append(parts, tr.PartPath(i))
		if err := p.agentFilePartWrite(tctx, node, parts[i], chunk); err != nil {
			p.removeFiles(ctx, node, tr.CleanupArgs(parts))
			return 0, qga.TransferError(tctx, fmt.Errorf("agent/file-write part %d of %d: %w", i+1, len(chunks), err))
		}
	}
	pid, err := p.agentExec(tctx, node, sendOnce, tr.StartArgs(parts))
	if err != nil {
		p.removeFiles(ctx, node, tr.CleanupArgs(parts))
		return 0, qga.TransferError(tctx, err)
	}
	return pid, nil
}

// removeFiles runs a removal command for files that no start will use, best
// effort, also after ctx ended. The stale-file sweep of a later apply script
// removes them if this fails.
func (p *Provider) removeFiles(ctx context.Context, node string, argv []string) {
	cctx, cancel := qga.CleanupContext(ctx)
	defer cancel()
	_, _ = p.agentExec(cctx, node, safeToRepeat, argv)
}

// GetExecStatus polls the result of a previously started script. A guest
// agent that does not know pid, because it restarted or already reported the
// process as exited, gives an error that wraps
// providertypes.ErrExecResultLost.
func (p *Provider) GetExecStatus(ctx context.Context, pid int64) (*providertypes.ExecStatus, error) {
	node, err := p.resolveNode(ctx)
	if err != nil {
		return nil, err
	}
	st, err := p.agentExecStatus(ctx, node, pid)
	if err != nil {
		if unknownPID(err) {
			return nil, fmt.Errorf("exec-status of pid %d: %w: %w", pid, providertypes.ErrExecResultLost, err)
		}
		return nil, err
	}
	qga.MarkApplyBusy(st)
	return st, nil
}

// agentErrorPrefix is the text that PVE puts before the description of an
// error answer of the guest agent (check_agent_error in qemu-server
// PVE/QemuServer/Agent.pm). The API answers such a failure with status 500.
const agentErrorPrefix = "Agent error: "

// unknownPID reports whether err is an answer with status 500 whose message
// is the guest agent error for an unknown process ID.
func unknownPID(err error) bool {
	var ae *apiError
	if !errors.As(err, &ae) || ae.status != http.StatusInternalServerError {
		return false
	}
	for _, msg := range ae.messages() {
		if desc, found := strings.CutPrefix(msg, agentErrorPrefix); found && qga.IsUnknownPID(desc) {
			return true
		}
	}
	return false
}

// agentPing pings the QEMU guest agent to verify it is responsive.
func (p *Provider) agentPing(ctx context.Context, node string) error {
	_, err := p.post(ctx, fmt.Sprintf("/api2/json/nodes/%s/qemu/%d/agent/ping", node, p.vmid), nil, safeToRepeat)
	return err
}

// fileWritePayload returns the agent/file-write request body that writes
// content to path.
func fileWritePayload(path string, content []byte) ([]byte, error) {
	return json.Marshal(map[string]string{
		"file":    path,
		"content": string(content),
	})
}

// agentFileWrite sends a fileWritePayload body to the agent file-write
// endpoint. The file is read by the start of the apply script that follows,
// so a write whose answer was lost is not sent again: a second write still
// running could change the file under the start.
func (p *Provider) agentFileWrite(ctx context.Context, node string, payload []byte) error {
	_, err := p.post(ctx, fmt.Sprintf("/api2/json/nodes/%s/qemu/%d/agent/file-write", node, p.vmid), payload, sendOnce)
	return err
}

// agentFilePartWrite writes data to the guest file path through the agent
// file-write endpoint. The content goes base64 encoded with encode=0, so PVE
// passes it to the guest agent as it is.
func (p *Provider) agentFilePartWrite(ctx context.Context, node, path string, data []byte) error {
	payload, err := json.Marshal(map[string]any{
		"file":    path,
		"content": base64.StdEncoding.EncodeToString(data),
		"encode":  0,
	})
	if err != nil {
		return err
	}
	return p.agentFileWrite(ctx, node, payload)
}

// agentExec runs a command asynchronously on the guest and returns the PID.
// rule says whether the command may run twice.
func (p *Provider) agentExec(ctx context.Context, node string, rule sendRule, command []string) (int64, error) {
	payload, err := json.Marshal(map[string]any{
		"command": command,
	})
	if err != nil {
		return 0, err
	}
	body, err := p.post(ctx, fmt.Sprintf("/api2/json/nodes/%s/qemu/%d/agent/exec", node, p.vmid), payload, rule)
	if err != nil {
		return 0, err
	}
	var result struct {
		Data struct {
			PID int64 `json:"pid"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return 0, fmt.Errorf("agent exec decode: %w", err)
	}
	if err := qga.CheckPID(result.Data.PID); err != nil {
		return 0, err
	}
	return result.Data.PID, nil
}

// agentExecStatus polls the execution status of a guest PID.
func (p *Provider) agentExecStatus(ctx context.Context, node string, pid int64) (*providertypes.ExecStatus, error) {
	body, err := p.get(ctx, fmt.Sprintf("/api2/json/nodes/%s/qemu/%d/agent/exec-status?pid=%d", node, p.vmid, pid))
	if err != nil {
		return nil, err
	}
	var result struct {
		Data struct {
			Exited   int    `json:"exited"`
			ExitCode *int   `json:"exitcode"`
			Signal   *int   `json:"signal"`
			OutData  string `json:"out-data"`
			ErrData  string `json:"err-data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("exec-status decode: %w", err)
	}
	stdout, _ := decodeBase64OrRaw(result.Data.OutData)
	stderr, _ := decodeBase64OrRaw(result.Data.ErrData)
	st := &providertypes.ExecStatus{Exited: result.Data.Exited != 0, Stdout: stdout, Stderr: stderr}
	if st.Exited {
		st.ExitCode, st.Signal = qga.ExitResult(result.Data.ExitCode, result.Data.Signal)
	}
	return st, nil
}

// decodeBase64OrRaw decodes a base64 string; returns the raw string if decoding fails.
func decodeBase64OrRaw(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return s, err
	}
	return string(b), nil
}
