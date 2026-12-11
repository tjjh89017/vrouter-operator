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

package kubevirt

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/streaming/pkg/httpstream"
	kubevirtv1 "kubevirt.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/tjjh89017/vrouter-operator/internal/provider/endpoint"
	"github.com/tjjh89017/vrouter-operator/internal/provider/flavor"
	"github.com/tjjh89017/vrouter-operator/internal/provider/qga"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// Clients holds the Kubernetes clients the provider uses to reach the cluster
// that runs the VM. Reader serves the VMI Get and the virt-launcher Pod List;
// Clientset and RestConfig serve the pod exec.
type Clients struct {
	Reader     client.Reader
	Clientset  kubernetes.Interface
	RestConfig *rest.Config
	// ExecTimeout bounds each pod exec; rest.Config.Timeout does not apply
	// to the exec stream. Zero means no bound.
	ExecTimeout time.Duration
	// ExecOutputLimit bounds the bytes kept from each of stdout and stderr
	// of a pod exec. Passing it stops the exec with an error. Zero means no
	// bound.
	ExecOutputLimit int
	// WriteChunk is the number of bytes of the apply transfer that one
	// guest-file-write carries. Zero means the largest that fits in one
	// virsh argument.
	WriteChunk int
	// Endpoints gates the requests of a remote cluster, and EndpointKey is
	// the key of its API server in it; nil for the local cluster.
	Endpoints   *endpoint.Registry
	EndpointKey string
}

// LocalClients returns Clients for the cluster the operator runs in. reader is
// the manager client; restCfg is the manager rest.Config.
func LocalClients(reader client.Reader, restCfg *rest.Config) (Clients, error) {
	cs, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return Clients{}, fmt.Errorf("build kubernetes client: %w", err)
	}
	return Clients{Reader: reader, Clientset: cs, RestConfig: restCfg}, nil
}

// Provider implements provider.Provider for KubeVirt via WebSocket pod exec into virt-launcher + QGA.
type Provider struct {
	clients   Clients
	vmName    string
	namespace string
	// vmi is the VMI that IsVMRunning read; pod is the virt-launcher pod that
	// findVirtLauncherPod chose. A Provider serves one reconcile, so both
	// spare later API requests without going stale for long.
	vmi *kubevirtv1.VirtualMachineInstance
	pod *corev1.Pod
	// transferTimeout bounds the guest calls of one apply transfer. Zero
	// means qga.TransferTimeout.
	transferTimeout time.Duration
	// noEndpointProbes keeps the requests to a remote API server from
	// probing it while it is held.
	noEndpointProbes bool
	// now returns the operator time; nil means time.Now.
	now func() time.Time
}

func (p *Provider) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// WithoutEndpointProbes makes p never probe a held remote API server: after
// the hold, its requests still fail at once until a caller that probes gets
// an answer from the server. The remote clients are shared by every
// controller, so the choice travels in the context of each request. It
// returns p.
func (p *Provider) WithoutEndpointProbes() *Provider {
	p.noEndpointProbes = true
	return p
}

// gateContext returns the context for the requests of one call to the API
// server. Without probes, a held server fails the call at once: the API
// discovery of the client sends its requests with a context of its own,
// which does not carry the mark of WithoutProbes.
func (p *Provider) gateContext(ctx context.Context) (context.Context, error) {
	if !p.noEndpointProbes {
		return ctx, nil
	}
	if err := p.clients.Endpoints.Check(p.clients.EndpointKey); err != nil {
		return ctx, err
	}
	return endpoint.WithoutProbes(ctx), nil
}

// New creates a KubeVirt provider bound to the given VM. The same code path
// serves the local cluster and a remote cluster; only clients differ.
func New(clients Clients, vmName, namespace string) *Provider {
	return &Provider{
		clients:   clients,
		vmName:    vmName,
		namespace: namespace,
	}
}

// IsVMRunning returns true if the VirtualMachineInstance exists and is not in a terminal phase.
func (p *Provider) IsVMRunning(ctx context.Context) (bool, error) {
	ctx, err := p.gateContext(ctx)
	if err != nil {
		return false, err
	}
	vmi := &kubevirtv1.VirtualMachineInstance{}
	if err := p.clients.Reader.Get(ctx, k8stypes.NamespacedName{Namespace: p.namespace, Name: p.vmName}, vmi); err != nil {
		if client.IgnoreNotFound(err) == nil {
			return false, nil // VMI not found = VM is stopped
		}
		return false, err
	}
	p.vmi = vmi
	switch vmi.Status.Phase {
	case kubevirtv1.Succeeded, kubevirtv1.Failed:
		return false, nil
	}
	return true, nil
}

// CheckReady verifies QGA responds to ping, detects the guest OS flavor, then
// polls the SubState of that flavor's router service until it reports "exited"
// — the service is a oneshot unit that runs to completion, so readiness is
// "has finished", not "is-active/running".
func (p *Provider) CheckReady(ctx context.Context) error {
	if _, err := p.runQGA(ctx, qga.CmdPing); err != nil {
		return fmt.Errorf("QGA not responding: %w", err)
	}

	fl, err := p.detectFlavor(ctx)
	if err != nil {
		return fmt.Errorf("detect guest OS flavor: %w", err)
	}
	unit := fl.RouterServiceUnit()

	out, err := p.runGuestExecCapture(ctx, fmt.Sprintf(qga.CmdExecServiceSubState, unit))
	if err != nil {
		return fmt.Errorf("service substate check: %w", err)
	}
	substate := strings.TrimSpace(out)
	if substate != "exited" {
		return fmt.Errorf("%s not ready (substate=%s)", unit, providertypes.Truncate(substate, providertypes.MaxEmbeddedText))
	}
	return nil
}

// detectFlavor reads /etc/os-release from the guest via QGA and resolves the
// guest OS flavor from its ID field. An unmappable ID is surfaced as an error.
func (p *Provider) detectFlavor(ctx context.Context) (flavor.Flavor, error) {
	out, err := p.runGuestExecCapture(ctx, qga.CmdExecOSRelease)
	if err != nil {
		return nil, fmt.Errorf("read /etc/os-release: %w", err)
	}
	id := parseOSReleaseID(out)
	if id == "" {
		return nil, fmt.Errorf("no ID field in /etc/os-release")
	}
	return flavor.ByID(id)
}

// runGuestExecCapture runs a guest-exec QGA command, polls guest-exec-status
// until the process exits, and returns its base64-decoded stdout. A process
// that does not exit normally with code 0 is reported as an error.
func (p *Provider) runGuestExecCapture(ctx context.Context, execCmd string) (string, error) {
	resp, err := p.runQGA(ctx, execCmd)
	if err != nil {
		return "", err
	}
	pid, err := startedPID(resp)
	if err != nil {
		return "", err
	}

	// Poll until the process exits (completes quickly in practice).
	for {
		st, err := p.GetExecStatus(ctx, pid)
		if err != nil {
			return "", err
		}
		if st.Exited {
			if !st.Succeeded() {
				return "", fmt.Errorf("guest-exec failed (%s)", st.ExitText())
			}
			return st.Stdout, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// parseOSReleaseID extracts the ID field from /etc/os-release content. Values
// may be quoted; surrounding quotes and whitespace are stripped. It matches
// only the exact "ID=" key, never "ID_LIKE=".
func parseOSReleaseID(content string) string {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "ID=") {
			continue
		}
		val := strings.TrimSpace(strings.TrimPrefix(line, "ID="))
		return strings.Trim(val, `"'`)
	}
	return ""
}

// maxArgStrlen is the longest execve argument Linux accepts, without its
// NUL: MAX_ARG_STRLEN = PAGE_SIZE*32 (include/uapi/linux/binfmts.h) with
// 4 KiB pages. Each QGA command is one argument of virsh in the
// virt-launcher container.
const maxArgStrlen = 32*4096 - 1

// maxWriteChunk is the largest piece of the transfer whose guest-file-write
// command (base64 content, fixed JSON, handle of up to 20 characters) fits in
// maxArgStrlen. It is the write size for the local cluster.
var maxWriteChunk = (maxArgStrlen - len(guestFileWriteArg(math.MinInt64, nil))) / 4 * 3

// guestFileWriteArg returns the guest-file-write command for content.
func guestFileWriteArg(handle int64, content []byte) string {
	return fmt.Sprintf(qga.CmdFileWrite, handle, base64.StdEncoding.EncodeToString(content))
}

// writeChunk returns the bytes of the transfer that one guest-file-write
// carries on this provider's path to the guest.
func (p *Provider) writeChunk() int {
	if p.clients.WriteChunk > 0 {
		return min(p.clients.WriteChunk, maxWriteChunk)
	}
	return maxWriteChunk
}

// ExecScript renders the vbash apply script, writes it compressed via QGA to
// a new part file for this call only, in as many guest-file-write calls as it
// needs, and starts it asynchronously with the start command that rebuilds
// and checks the script before it runs it. Returns the guest-exec PID for
// polling.
func (p *Provider) ExecScript(ctx context.Context, config, commands string, save bool) (int64, error) {
	content, err := qga.RenderTransferScript(config, commands, save)
	if err != nil {
		return 0, fmt.Errorf("render script: %w", err)
	}
	tr, err := qga.NewTransfer("KubeVirt", content)
	if err != nil {
		return 0, err
	}
	tctx, cancel := context.WithTimeout(ctx, cmp.Or(p.transferTimeout, qga.TransferTimeout))
	defer cancel()

	chunks := tr.Chunks(p.writeChunk())
	parts := []string{tr.PartPath(0)}
	if created, err := p.writeFile(tctx, parts[0], chunks); err != nil {
		if created {
			p.removeFiles(ctx, tr.CleanupArgs(parts))
		}
		return 0, qga.TransferError(tctx, err)
	}

	resp, err := p.runQGA(tctx, qga.GuestExec(tr.StartArgs(parts), true))
	if err != nil {
		p.removeFiles(ctx, tr.CleanupArgs(parts))
		return 0, qga.TransferError(tctx, fmt.Errorf("guest-exec: %w", err))
	}
	return startedPID(resp)
}

// startedPID returns the process ID of a guest-exec reply.
func startedPID(resp string) (int64, error) {
	var result struct {
		Return struct {
			PID int64 `json:"pid"`
		} `json:"return"`
	}
	if err := json.Unmarshal([]byte(resp), &result); err != nil {
		return 0, fmt.Errorf("guest-exec parse: %w", err)
	}
	if err := qga.CheckPID(result.Return.PID); err != nil {
		return 0, err
	}
	return result.Return.PID, nil
}

// writeFile writes chunks in order to the guest file path on one QGA file
// handle. A write that the guest agent reports shorter than its chunk fails
// the transfer, so that the start is not sent for a file with a gap. It
// closes the handle on a failed write, best effort. created reports whether
// the guest agent opened the file, so that the caller removes it after a
// failure.
func (p *Provider) writeFile(ctx context.Context, path string, chunks [][]byte) (created bool, err error) {
	openResp, err := p.runQGA(ctx, fmt.Sprintf(qga.CmdFileOpen, path))
	if err != nil {
		return false, fmt.Errorf("guest-file-open: %w", err)
	}
	var openResult struct {
		Return int64 `json:"return"`
	}
	if err := json.Unmarshal([]byte(openResp), &openResult); err != nil {
		return true, fmt.Errorf("guest-file-open parse: %w", err)
	}
	handle := openResult.Return

	for i, chunk := range chunks {
		if err := p.writeChunkTo(ctx, handle, chunk); err != nil {
			// Best effort: an open handle stays in the guest agent until closed.
			cctx, cancel := qga.CleanupContext(ctx)
			_, _ = p.runQGA(cctx, fmt.Sprintf(qga.CmdFileClose, handle))
			cancel()
			return true, fmt.Errorf("guest-file-write %d of %d: %w", i+1, len(chunks), err)
		}
	}
	if _, err := p.runQGA(ctx, fmt.Sprintf(qga.CmdFileClose, handle)); err != nil {
		return true, fmt.Errorf("guest-file-close: %w", err)
	}
	return true, nil
}

// writeChunkTo writes chunk on the guest file handle and checks the count
// of bytes that the guest agent reports written.
func (p *Provider) writeChunkTo(ctx context.Context, handle int64, chunk []byte) error {
	resp, err := p.runQGA(ctx, guestFileWriteArg(handle, chunk))
	if err != nil {
		return err
	}
	var result struct {
		Return struct {
			Count int `json:"count"`
		} `json:"return"`
	}
	if err := json.Unmarshal([]byte(resp), &result); err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	if result.Return.Count != len(chunk) {
		return fmt.Errorf("the guest agent wrote %d of %d bytes", result.Return.Count, len(chunk))
	}
	return nil
}

// removeFiles runs a removal command for files that no start will use, best
// effort, also after ctx ended. The stale-file sweep of a later apply script
// removes them if this fails.
func (p *Provider) removeFiles(ctx context.Context, argv []string) {
	cctx, cancel := qga.CleanupContext(ctx)
	defer cancel()
	_, _ = p.runQGA(cctx, qga.GuestExec(argv, false))
}

// GetExecStatus polls the result of a previously started script via
// guest-exec-status. A guest agent that does not know pid, because it
// restarted or already reported the process as exited, gives an error that
// wraps providertypes.ErrExecResultLost.
func (p *Provider) GetExecStatus(ctx context.Context, pid int64) (*providertypes.ExecStatus, error) {
	resp, err := p.runQGA(ctx, fmt.Sprintf(qga.CmdExecStatus, pid))
	if err != nil {
		if unknownPID(err) {
			return nil, fmt.Errorf("guest-exec-status of pid %d: %w: %w", pid, providertypes.ErrExecResultLost, err)
		}
		return nil, fmt.Errorf("guest-exec-status: %w", err)
	}
	var result struct {
		Return struct {
			Exited   bool   `json:"exited"`
			ExitCode *int   `json:"exitcode"`
			Signal   *int   `json:"signal"`
			OutData  string `json:"out-data"`
			ErrData  string `json:"err-data"`
		} `json:"return"`
	}
	if err := json.Unmarshal([]byte(resp), &result); err != nil {
		return nil, fmt.Errorf("guest-exec-status parse: %w", err)
	}
	stdout, _ := decodeBase64OrEmpty(result.Return.OutData)
	stderr, _ := decodeBase64OrEmpty(result.Return.ErrData)
	st := &providertypes.ExecStatus{Exited: result.Return.Exited, Stdout: stdout, Stderr: stderr}
	if st.Exited {
		st.ExitCode, st.Signal = qga.ExitResult(result.Return.ExitCode, result.Return.Signal)
	}
	qga.MarkApplyBusy(st)
	return st, nil
}

// runQGA runs a QGA JSON command via virsh qemu-agent-command inside the virt-launcher pod.
func (p *Provider) runQGA(ctx context.Context, agentCmd string) (string, error) {
	pod, err := p.findVirtLauncherPod(ctx)
	if err != nil {
		return "", err
	}
	domain := p.namespace + "_" + p.vmName
	stdout, stderr, err := p.execInPod(ctx, pod.Namespace, pod.Name,
		[]string{"virsh", "qemu-agent-command", domain, agentCmd})
	if err != nil {
		return "", &virshError{stderr: stderr, err: err}
	}

	// QGA errors are returned as JSON {"error": {...}} in stdout.
	var qgaErr struct {
		Error *struct {
			Desc string `json:"desc"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(stdout), &qgaErr); err == nil && qgaErr.Error != nil {
		return "", fmt.Errorf("QGA error: %s", providertypes.Truncate(qgaErr.Error.Desc, providertypes.MaxEmbeddedText))
	}
	return stdout, nil
}

// virshError is a virsh run in the virt-launcher pod that failed, or a pod
// exec that did not complete.
type virshError struct {
	stderr string
	err    error
}

func (e *virshError) Error() string {
	return fmt.Sprintf("virsh exec failed (stderr: %s): %v", providertypes.Truncate(e.stderr, providertypes.MaxEmbeddedText), e.err)
}

func (e *virshError) Unwrap() error { return e.err }

// agentErrorPrefix is the text that libvirt puts before the description of
// an error answer of the guest agent to guest-exec-status
// (qemuAgentCheckError in src/hypervisor/qemu_agent.c, formerly
// src/qemu/qemu_agent.c). virsh prints it on stderr after the error class,
// "error: internal error: " up to libvirt 11.1 and "error: guest agent
// command failed: " from libvirt 11.2 on, and exits 1. The match starts at
// this prefix, so it does not depend on the class.
const agentErrorPrefix = "unable to execute QEMU agent command 'guest-exec-status': "

// unknownPID reports whether err is a failed virsh run whose stderr holds a
// line that ends with the guest agent error for an unknown process ID.
func unknownPID(err error) bool {
	var ve *virshError
	if !errors.As(err, &ve) {
		return false
	}
	for _, line := range strings.Split(ve.stderr, "\n") {
		// A carriage return before the newline is not part of the description,
		// so the match does not depend on the line ending of the stream.
		line = strings.TrimSuffix(line, "\r")
		if _, desc, _ := strings.Cut(line, agentErrorPrefix); qga.IsUnknownPID(desc) {
			return true
		}
	}
	return false
}

// ErrNoLauncherPod reports that the VMI has no running virt-launcher pod on
// its node, for example while it starts or while a migration hands over. It
// is a transient state: the caller retries later.
var ErrNoLauncherPod = errors.New("no running virt-launcher pod")

// findVirtLauncherPod returns the virt-launcher pod that runs the VMI now.
// It applies the rule of KubeVirt's controller.CurrentVMIPod (pods that the
// VMI controls, on vmi.status.nodeName, newest first) and also skips pods
// that are not Running or are terminating, such as the finished source pod
// of a live migration.
func (p *Provider) findVirtLauncherPod(ctx context.Context) (*corev1.Pod, error) {
	if p.pod != nil {
		return p.pod, nil
	}
	ctx, err := p.gateContext(ctx)
	if err != nil {
		return nil, err
	}
	vmi := p.vmi
	if vmi == nil {
		vmi = &kubevirtv1.VirtualMachineInstance{}
		if err := p.clients.Reader.Get(ctx, k8stypes.NamespacedName{Namespace: p.namespace, Name: p.vmName}, vmi); err != nil {
			return nil, fmt.Errorf("get VMI: %w", err)
		}
		p.vmi = vmi
	}
	podList := &corev1.PodList{}
	if err := p.clients.Reader.List(ctx, podList, client.InNamespace(vmi.Namespace), client.MatchingLabels{
		kubevirtv1.AppLabel:       "virt-launcher",
		kubevirtv1.CreatedByLabel: string(vmi.UID),
	}); err != nil {
		return nil, fmt.Errorf("list virt-launcher pods: %w", err)
	}
	var best *corev1.Pod
	for i := range podList.Items {
		pod := &podList.Items[i]
		if !metav1.IsControlledBy(pod, vmi) || pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil {
			continue
		}
		if vmi.Status.NodeName != "" && pod.Spec.NodeName != vmi.Status.NodeName {
			continue
		}
		// The name breaks a tie, so the result does not depend on list order.
		if best == nil || best.CreationTimestamp.Before(&pod.CreationTimestamp) ||
			(best.CreationTimestamp.Equal(&pod.CreationTimestamp) && pod.Name > best.Name) {
			best = pod
		}
	}
	if best == nil {
		return nil, fmt.Errorf("%w for VMI %s/%s (phase %q, node %q)",
			ErrNoLauncherPod, vmi.Namespace, vmi.Name, vmi.Status.Phase, vmi.Status.NodeName)
	}
	p.pod = best
	return best, nil
}

// MinKubernetesVersion is the first Kubernetes version whose API server
// serves the v5 WebSocket exec protocol by default.
const MinKubernetesVersion = "1.30"

// virtLauncherContainer is the virt-launcher container that runs virsh.
const virtLauncherContainer = "compute"

// execInPod runs a command in the virt-launcher container over the WebSocket
// exec protocol and returns stdout + stderr.
func (p *Provider) execInPod(ctx context.Context, namespace, podName string, command []string) (string, string, error) {
	ctx, err := p.gateContext(ctx)
	if err != nil {
		return "", "", err
	}
	if p.clients.ExecTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, p.clients.ExecTimeout)
		defer cancel()
	}
	// client-go only logs a write error of the output copy and keeps
	// reading, so a buffer past its limit cancels the exec itself.
	ctx, cancelCause := context.WithCancelCause(ctx)
	defer cancelCause(nil)
	exec, err := remotecommand.NewWebSocketExecutor(p.clients.RestConfig, "GET", p.execURL(namespace, podName, command))
	if err != nil {
		return "", "", fmt.Errorf("WebSocket executor: %w", err)
	}
	stdout := &limitedBuffer{name: "stdout", limit: p.clients.ExecOutputLimit, onOverflow: cancelCause}
	stderr := &limitedBuffer{name: "stderr", limit: p.clients.ExecOutputLimit, onOverflow: cancelCause}
	err = exec.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdout: stdout,
		Stderr: stderr,
	})
	if cause := context.Cause(ctx); err != nil && errors.Is(cause, errExecOutputTooLarge) {
		err = cause
	}
	return stdout.String(), stderr.String(), explainUpgradeFailure(err)
}

// execURL returns the URL of the exec request; the command travels in its
// query.
func (p *Provider) execURL(namespace, podName string, command []string) string {
	return p.clients.Clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(podName).
		Namespace(namespace).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: virtLauncherContainer,
			Command:   command,
			Stdout:    true,
			Stderr:    true,
		}, k8sscheme.ParameterCodec).
		URL().String()
}

// errExecOutputTooLarge reports that a pod exec passed ExecOutputLimit.
var errExecOutputTooLarge = errors.New("pod exec output too large")

// limitedBuffer is a bytes.Buffer safe for concurrent use, because when the
// context ends, StreamWithContext returns while client-go's copy goroutines
// may still write. With a non-zero limit it keeps at most limit bytes and
// calls onOverflow once when a write would pass the limit.
type limitedBuffer struct {
	name       string
	limit      int
	onOverflow context.CancelCauseFunc
	mu         sync.Mutex
	buf        bytes.Buffer
	overflowed bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.overflowed {
		return 0, errExecOutputTooLarge
	}
	if b.limit > 0 && b.buf.Len()+len(p) > b.limit {
		b.overflowed = true
		err := fmt.Errorf("%w: %s passed %d bytes", errExecOutputTooLarge, b.name, b.limit)
		b.onOverflow(err)
		return 0, err
	}
	return b.buf.Write(p)
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// explainUpgradeFailure adds the version requirement to a WebSocket upgrade
// failure that an API server without the v5 exec protocol gives. client-go
// reports such a failure in one of three forms:
//   - the server completed the handshake with an older subprotocol
//     ("invalid protocol, expected one of ...");
//   - a plain-text 400 body that parses as an empty status (code 0, no reason);
//   - a 400 body that does not parse as a status ("... (400 Bad Request): ...").
//
// Every other failure, including each JSON API status (a 400 one too) and
// proxy errors such as 502, is returned as is.
func explainUpgradeFailure(err error) error {
	var upgradeErr *httpstream.UpgradeFailureError
	if !errors.As(err, &upgradeErr) || upgradeErr.Cause == nil {
		return err
	}
	if !olderServerFailure(upgradeErr.Cause) {
		return err
	}
	return fmt.Errorf("pod exec needs the v5 WebSocket exec protocol (Kubernetes %s or later, "+
		"API server feature gate TranslateStreamCloseWebsocketRequests on): %w", MinKubernetesVersion, err)
}

func olderServerFailure(cause error) bool {
	var statusErr *apierrors.StatusError
	if errors.As(cause, &statusErr) {
		return statusErr.ErrStatus.Code == 0 && statusErr.ErrStatus.Reason == ""
	}
	msg := cause.Error()
	if strings.HasPrefix(msg, "invalid protocol, expected one of") {
		return true
	}
	_, body, found := strings.Cut(msg, fmt.Sprintf("(%d %s)", http.StatusBadRequest, http.StatusText(http.StatusBadRequest)))
	if !found {
		return false
	}
	// A JSON body is an API Status that was cut before it could be decoded,
	// so the 400 comes from the API server, not from an older kubelet.
	body = strings.TrimSpace(strings.TrimPrefix(body, ":"))
	return !strings.HasPrefix(body, "{")
}

func decodeBase64OrEmpty(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	b, err := base64.StdEncoding.DecodeString(s)
	return string(b), err
}
