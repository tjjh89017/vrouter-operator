# vRouter-Operator Design Spec

> CRD Architecture & Controller Design
>
> This document reflects the **implemented** state of the codebase.
> For planned features, see [TODO.md](TODO.md). For proposals, see [proposals/](proposals/).

---

## 1. Overview

vRouter-Operator is a Kubernetes Operator that manages VyOS virtual router configuration running on virtualization platforms. Through a provider abstraction layer, it supports multiple virtualization backends (KubeVirt, Proxmox VE, vrouter-daemon for bare metal or any VM, etc.). The default provider is KubeVirt (same cluster), which delivers configuration via qemu-guest-agent (QGA) over a virtio channel — no network reachability or sidecar container injection required.

---

## 2. Architecture

### 2.1 Controller Flow

```
VRouterTemplate + VRouterParams + VRouterTarget + VRouterBinding
         │
   BindingController
   → resolve targetRefs
   → merge params (paramsRefs → binding → target)
   → render and concatenate templates in order
   → create/update VRouterConfig per router (ownerRef → Binding)
         │
   VRouterController
   → dispatch to provider: ExecScript(config, commands, save)
   → provider renders the internal script template, writes it to the
     router, and executes it, all via QGA (see §7.4/§7.5)
   → poll GetExecStatus, update VRouterConfig status
```

### 2.2 Provider Abstraction

Each provider instance is bound to a specific target router at construction time:

```go
type Provider interface {
    // IsVMRunning checks whether the underlying VM is in a running (non-stopped) state.
    IsVMRunning(ctx context.Context) (bool, error)
    // CheckReady verifies the router is reachable and ready to accept config.
    // KubeVirt/Proxmox: QGA responds to ping, the guest OS flavor is read
    // from the ID of /etc/os-release, then `systemctl show -p SubState
    // <unit>` of that flavor's router unit (vyos-router.service,
    // dozenos-router.service) must exit and report substate "exited" — the
    // unit is a oneshot that runs to completion, so readiness is "has
    // finished", not "is-active/running".
    // An unknown flavor is not ready on KubeVirt. On Proxmox, when the read
    // of /etc/os-release ran but gave no supported ID (unknown ID, no ID
    // line, non-zero exit such as a missing file), vyos-router.service is
    // checked, as before the flavor detection, and a failure of that check
    // says that the flavor was not detected and the default was used; an
    // error of the guest agent itself stays an error.
    // vrouter-daemon: no-op (a successful IsVMRunning already implies the
    // agent connection is up and ready).
    CheckReady(ctx context.Context) error
    // ExecScript renders and applies the given VyOS config asynchronously.
    // config is a VyOS config block, commands is a block of configure-mode
    // commands, save controls whether the running config is persisted to
    // disk after commit. Returns a provider-specific handle (e.g. PID) for
    // polling via GetExecStatus.
    ExecScript(ctx context.Context, config, commands string, save bool) (handle int64, err error)
    // GetExecStatus polls the result of a previously started ExecScript call.
    GetExecStatus(ctx context.Context, handle int64) (*ExecStatus, error)
}

type ExecStatus struct {
    Exited   bool
    ExitCode int // code of a normal exit; -1 when the process has none
    Signal   int // signal that ended the process, or 0
    Stdout   string
    Stderr   string
}
```

`ExecStatus.Succeeded()` is true only for a normal exit with code 0 (`Exited`, `Signal == 0`, `ExitCode == 0`). A QGA `guest-exec-status` reply for a process that a signal ended has `signal` and no `exitcode` (QEMU `qga/commands.c`, `WIFSIGNALED`). The KubeVirt and Proxmox providers read `exitcode` as optional: a missing `exitcode` gives `ExitCode = -1`, never 0, and `signal` fills `Signal`. The vrouter-daemon agent reports a signal death as exit code -1 (Go `exec.ExitError.ExitCode()`), so the daemon provider needs no signal field. The readiness probes (`CheckReady`, flavor detection) use the same rule: a probe command that a signal ended fails the probe even if its partial output looks ready. Both providers run one shared readiness check (`qga.CheckReady` over the `qga.Guest` interface: ping, start of a command with captured output, status read); only the transport differs. An `/etc/os-release` ID without a flavor (`internal/provider/flavor`) fails the check instead of guessing a unit. The flavor detection on Proxmox has not run against a real Proxmox VE host; it uses the same `agent/exec` and `agent/exec-status` calls as the substate read.

**Lost exec result (KubeVirt, Proxmox).** The guest agent forgets a process when the agent restarts (also with a guest reboot) and when it has reported the process as exited once: `guest-exec-status` removes a finished process from its list in the same reply that carries its result (QEMU `qga/commands.c`). A later `guest-exec-status` for that pid gets an agent error with class `GenericError` and the description `Invalid parameter 'pid'` (QEMU before 8.2, `QERR_INVALID_PARAMETER`) or `PID ld does not exist` (QEMU 8.2 and later; the format lacks its `%`, so the text holds the letters of `PRId64`, `ld` or `lld`, instead of the number). The description is the only part that tells this error from other failures of the command. Both providers match it whole and return an error that wraps `ErrExecResultLost`, so the controller dispatches the configuration again (§7.2 step 4); any other text stays a plain error:

- KubeVirt: libvirt turns the agent error into a virsh failure with exit code 1 and the text `unable to execute QEMU agent command 'guest-exec-status': <description>` on stderr (`qemuAgentCheckError` in libvirt `src/hypervisor/qemu_agent.c`, formerly `src/qemu/qemu_agent.c`). virsh puts the error class before it: `error: internal error: ` up to libvirt 11.1, `error: guest agent command failed: ` from libvirt 11.2 on. The provider looks for a stderr line that ends with that text after `...command 'guest-exec-status': `, so it matches both forms, and it ignores a carriage return at the end of the line.
- Proxmox: qemu-server dies with `Agent error: <description>` (`check_agent_error` in `PVE/QemuServer/Agent.pm`), and the API answers status 500 with that message as the reason phrase of the status line, and in pve-http-server releases from 2025 on (Proxmox bug 6503) also in the `message` field of the JSON body. The provider checks both, for a 500 answer only.

The texts come from the QEMU, libvirt and qemu-server sources; no CI job runs a guest agent that forgets a pid during an apply, so the match is not verified against a real guest. **Lost results are bounded.** Each dispatch after a lost result runs the apply script again, so the configuration is loaded again each time. The controller dispatches one generation at most three times when each result is lost; then the config is Failed with reason ResultLost (§7.2 step 4). A reboot that the target records starts the count again: the poll of an exec forgets the count when the target's `lastRebootTime` is later than the start of the last exec whose result was lost, also when the target records the reboot only after the next dispatch (Proxmox and remote KubeVirt learn the boot time from the guest, so they can record it late). An in-cluster KubeVirt target records no reboot time, so a guest reboot during an apply counts as a lost result there, and three in a row for one generation end in Failed. The vrouter-daemon provider also reports a lost result for a handle that it no longer knows (for example after an operator restart), so the bound applies to it too. Two cases reach the bound:

- A remote KubeVirt target whose apply output makes the `guest-exec-status` reply pass the 1 MiB remote exec output cap (§9.6.1): the poll that carries the result fails, the next poll finds the pid unknown, and every new run gives the same output.
- An apply that restarts the guest agent before the result is read: the restarted agent does not know the pid, and every new run restarts it again. An apply that reboots the guest is different: the target records each reboot (Proxmox, remote KubeVirt), which starts the count again and forces one apply per reboot anyway.

An optional interface, `types.BootIdentifier`, lets a provider read an identity of the current guest boot:

```go
type BootIdentifier interface {
    // BootID returns an ID that changes on every boot of the guest and the
    // time that boot started, on the operator clock. An error means that
    // the guest did not answer; it says nothing about a reboot.
    BootID(ctx context.Context) (id string, bootTime time.Time, err error)
}
```

Only the KubeVirt provider implements it, and only VRouterTargetController uses it, for a VM in a remote KubeVirt cluster (§7.6, experimental).

A provider call that cannot reach the API, API server or daemon behind it returns an `*endpoint.UnreachableError` (§2.5). The controllers treat it as "no answer", not as a result.

There is no separate `WriteFile` step on the interface: each provider's `ExecScript` renders the internal script (§7.4) from the raw `config`/`commands`/`save` it is given, then writes and executes it via QGA (KubeVirt, Proxmox) or hands the raw config to the remote agent to render and run (vrouter-daemon, §9.8) — script rendering is a provider-internal concern, not something the controller does upfront. The script file (a new `/root/vrouter-apply-<random>.sh` per dispatch, §7.4), the compressed part files that carry it, and the start command (a fixed `/bin/sh` program that rebuilds the script, checks its sha256 and runs `/bin/vbash`, §7.5) are chosen inside the KubeVirt/Proxmox providers.

### 2.3 KubeVirt Provider (Default)

Uses a client-go pod exec into the virt-launcher pod to run QGA commands. No libvirt TCP API required.

**Exec transport.** The exec uses only the WebSocket remote-command protocol `v5.channel.k8s.io` (`remotecommand.NewWebSocketExecutor`, an HTTP `GET` upgrade), on the local and the remote path. There is no SPDY fallback: the SPDY upgrade reads the server's answer without honoring the context deadline, and a server could force the fallback with an upgrade failure.

- **Minimum Kubernetes version: 1.30**, for the operator's own cluster (local KubeVirt targets) and for every remote cluster. The API server serves the v5 protocol through the feature gate `TranslateStreamCloseWebsocketRequests`: alpha and off by default in 1.29, beta and on by default in 1.30, GA and locked on in 1.38 (source: `test/compatibility_lifecycle/reference/versioned_feature_list.yaml` in kubernetes/kubernetes, tags v1.35.0 and v1.37.0 for alpha/beta, the master branch and the v1.38.0 release candidates for GA). A cluster that is older, or that turns the gate off, fails every exec.
- **Unsupported protocol error**: such a server rejects the upgrade with a 400 Bad Request that is not a JSON API status (the kubelet stream server's plain-text "requested protocol(s) are not supported"), or completes it with an older subprotocol. The provider wraps exactly these failures so the error says that pod exec needs the v5 WebSocket exec protocol (Kubernetes 1.30 or later, `TranslateStreamCloseWebsocketRequests` on). It recognizes them in the forms client-go reports: an "invalid protocol" subprotocol mismatch, a plain-text 400 body that client-go parses as an empty status (code 0, no reason), or a non-status cause that names "(400 Bad Request)" and whose body after it does not start with `{`. Every JSON API status, including a 400 whose body is longer than the 1024 bytes that the WebSocket client keeps and so cannot be decoded, and a 400 such as "cannot exec into a container in a completed pod", and every other failure, such as a 403 Forbidden or a proxy's 502, is returned unchanged, so it is not mistaken for an old cluster.
- **Deadline**: the local exec is bounded by `kubevirt.LocalExecTimeout` (30s). The longest legitimate local exec is the `guest-file-write` of an apply script, one virsh argument of at most 128 KiB (§7.5), which takes well under a second; without a bound an exec on a hung guest agent had no upper limit. The remote exec is bounded by `kubevirt.RemoteExecTimeout` (§9.6.1).

The VM can run in the operator's own cluster (the default) or in a remote KubeVirt cluster that `spec.provider.kubevirt.kubeconfig` selects (§9.6). Both cases share one code path: `provider.New` builds a `kubevirt.Clients` set (a reader for the VMI Get and the virt-launcher Pod List, plus a clientset and `rest.Config` for the pod exec) and passes it to `kubevirt.New`.

- **Local** (`kubeconfig` omitted): the reader is the manager's cached client and the exec uses the manager's `rest.Config`.
- **Remote** (`kubeconfig` set): the clients come from a remote client cache (§9.6.1). The VMI Get, the Pod List and the pod exec all go to the remote cluster; the reader is an uncached controller-runtime client. Nothing falls back to the local cluster: a missing or rejected kubeconfig is a provider build error.

```go
req := clientset.CoreV1().RESTClient().Post().
    Resource("pods").
    Name(virtLauncherPod).
    Namespace(namespace).
    SubResource("exec").
    VersionedParams(&corev1.PodExecOptions{
        Container: "compute",
        Command: []string{"virsh", "qemu-agent-command", domain, agentCmd},
    }, scheme.ParameterCodec)
```

**virt-launcher pod selection.** A VMI can have more than one virt-launcher pod: the source and target pods during a live migration, the finished source pod after it, and a terminating pod. The provider selects the pod with the rule of KubeVirt's `controller.CurrentVMIPod`, plus a phase filter:

- List the pods in the VMI namespace with the labels `kubevirt.io=virt-launcher` and `kubevirt.io/created-by=<VMI UID>`, and keep those that the VMI controls (controller owner reference).
- Keep the pods in phase `Running` that have no `deletionTimestamp`.
- When `vmi.status.nodeName` is set, keep the pods on that node. During a migration it names the source node until the target takes over.
- Take the newest pod by `creationTimestamp`; the pod name breaks a tie.

The deprecated label `vm.kubevirt.io/name` is not used: its value is `spec.hostname`, or the VMI name cut at the first dot, so it can miss the pod or match the pod of another VM. When no pod qualifies, the lookup returns the wrapped error `kubevirt.ErrNoLauncherPod`. It surfaces through `CheckReady`, so VRouterController requeues after 10s (§7.2 step 3) and does not set `Failed`. There is no fallback to a pod on another node: during a migration, that pod's domain is not active yet.

The provider keeps the VMI that `IsVMRunning` read and the pod it selected for the rest of the reconcile (a provider serves one reconcile). One reconcile therefore makes one VMI Get and at most one Pod List, however many QGA commands it runs. If `IsVMRunning` did not run first, the lookup gets the VMI itself.

### 2.4 Proxmox VE Provider

Uses Proxmox REST API to execute QGA commands on remote Proxmox nodes. API credentials and endpoints are managed by a `ProxmoxCluster` CRD; `VRouterTarget` references the cluster via `spec.provider.proxmox.clusterRef`. Supports endpoint failover (tries endpoints in order).

HTTP client: the operator keeps two shared Proxmox API clients for the life of the process, one that verifies TLS certificates and one for `insecureSkipTLSVerify: true` (`proxmox.HTTPClient` in `internal/provider/proxmox/httpclient.go`). The Proxmox provider and the ProxmoxClusterController pick one of the two from the cluster's current `insecureSkipTLSVerify` on every reconcile, so a change to that field or to `endpoints` takes effect at the next reconcile. Both clients use a 30s per-request timeout and the proxy settings from the environment. The controllers wrap the shared transport with the endpoint gate (§2.5, `proxmox.GatedHTTPClient`), which then applies the 30s timeout itself. An endpoint that does not answer is skipped at once, and the next endpoint is tried; when every endpoint is held, the error is an `*endpoint.UnreachableError` with the earliest retry time. Each call site of the provider states whether its request is safe to repeat:

| Request | Class |
|---------|-------|
| GET: cluster resources, VM status, `agent/exec-status` | safe to repeat |
| `agent/ping` | safe to repeat |
| `agent/exec` of a read-only command (the `cat /etc/os-release` and the `systemctl show` of `CheckReady`; the `cat /proc/uptime` of the ProxmoxCluster sync) | safe to repeat |
| `agent/exec` of `rm -f` of script or part files that no run uses | safe to repeat: a second run removes nothing more |
| `agent/file-write` of the apply script or of a part | once: the start that follows reads the file, and a second write still in progress could change it |
| `agent/exec` that starts the apply script (`vbash` or the start command of a transfer in parts) | once |

The ProxmoxCluster sync (§7.3) has its own loop over the endpoints for its read-only requests (`fetchClusterResources`, `fetchGuestUptime`): it also goes to the next endpoint after an HTTP error answer. The provider requests below stop at the first HTTP answer. A request that is safe to repeat goes to the next endpoint after any network error, and the Go transport sends it again on a new connection when the server closed a kept-alive connection before it answered (the request carries an `Idempotency-Key` entry with no value, which marks it for the transport and sends no header). A request that runs once goes to the next endpoint only when it got no connection to the current one (the dial failed, or the gate held the endpoint): once it reached an endpoint, the guest command may have started, and every endpoint reaches the same guest, so sending it again would run the command twice. Such a request returns its error instead. For an exec the controller handles it as any failed dispatch (§7.2): the reconcile returns the error and the next reconcile dispatches again; the guest lock of the apply script makes that run wait for, or find busy (ApplyBusy, retried), a run still in progress, so the config is not marked Failed for a command that ran, and the first run's result is never read. An answer of an endpoint (an HTTP error status, an authentication error, a TLS failure) keeps its own error, also when another endpoint is held. Reusing them lets every reconcile reuse pooled keep-alive connections instead of opening a new TLS connection per reconcile. The clients hold no credentials and no cookie jar: every request carries its own cluster's API token in the `Authorization` header, so clusters that share an endpoint can share a pooled connection but never each other's token. The two clients never share a connection pool, so a connection set up without certificate verification is never reused for a cluster that requires it. The pool is bounded: at most 16 idle connections per endpoint and 100 in total per client, and an idle connection closes after 90s, so endpoints of deleted clusters do not accumulate.

### 2.5 Endpoint State

Each controller has one reconcile worker. An endpoint that accepts connections and never answers held that worker for the full timeout of each call (10s for a TLS handshake, 30s for a request, 20s for a gRPC connect), once for every object behind it, one after the other. With 20 configs behind one silent Proxmox API, a config behind a working API waited up to 600s each time it was queued, and the configs behind the dead API backed off to 1000s with "Reconciler error" lines. The endpoint state (`internal/provider/endpoint`) makes a dead endpoint cost about one timeout per hold.

`cmd/main.go` creates one `endpoint.Registry` and gives it to the VRouterConfig, VRouterTarget and ProxmoxCluster controllers and to the remote KubeVirt client cache, so a failure that one controller sees spares the others. The state is in memory only; an operator restart forgets it, which costs one timeout per dead endpoint.

| Provider | Endpoint key | Gated calls |
|----------|--------------|-------------|
| Proxmox | `scheme://host:port` of each entry of `ProxmoxCluster.spec.endpoints` | every API request of the provider and of the ProxmoxCluster sync |
| KubeVirt, remote (experimental) | `scheme://host:port` of the kubeconfig server | every request of the remote clients, also the WebSocket upgrade of a pod exec (a `wss` URL has the key of its `https` URL) |
| vrouter-daemon | `grpc://<address>` | `IsConnected` of `IsVMRunning`; `ApplyConfig` is not gated |
| KubeVirt, local | none | none: the operator's own API server; the local exec has a 30s deadline (§2.3) |

**Outcome of a call.**

- No answer (Failed): no connection (refused, DNS failure, no route, a reset before the connection was set up, or no connection within `endpoint.ConnectTimeout`), a request without a connection that waited at least nine tenths of its request timeout (also when a deadline of the caller ended it), a request on a connection without an answer within the request timeout of the gate, and for the daemon gRPC `DeadlineExceeded` of `IsConnected` (bounded at 5s) or `Unavailable` of a failed dial.
- Answer (Reached): any HTTP response, also 4xx and 5xx; a TLS failure that the server caused (a certificate that is not trusted, a TLS alert, a record that is not TLS); a refused exec upgrade; any other gRPC status. The error of an answer is returned unchanged, with its present message and handling. The headers of a response are the answer: a body that does not come in time fails its read at the request timeout, and the endpoint is not held.
- Unknown: a call whose caller canceled it, at any stage; a call whose caller's deadline ended it on a connection (an exec upgrade that waits for a slow kubelet, the 10s guest uptime read of a sync on a slow guest agent), or before a connection and before nine tenths of its timeout; and a connection that the endpoint closed or reset without an answer (EOF, reset, broken pipe, and the "server closed idle connection" error of the Go transport for a request sent on a kept-alive connection that the server had closed; for the daemon an `Unavailable` of a closed stream), as the endpoint is alive at the TCP level and the call cost no wait. It changes nothing.

**Connection bound.** Every gated HTTP request, a pod exec upgrade too, must set up its connection (name lookup, TCP connect, TLS handshake) within `endpoint.ConnectTimeout` (10s); a working endpoint connects within a second. Without it a request to an address that drops packets spends its whole timeout (30s) before the endpoint is held, and each probe of it costs as long again. A pod exec had no handshake bound of its own before (the WebSocket dialer of client-go sets none, and the 30s exec deadline was the only end); the connection bound is now what ends a silent TLS handshake of a request or an exec.

**Hold.** The first Failed call holds the endpoint for `endpoint.HoldInitial` (15s, half the longest call timeout). While it is held, every call to it fails at once with an `*endpoint.UnreachableError` and sends nothing. After the hold, one call is the probe; the other calls still fail at once until the probe ends, for at most `endpoint.ProbeLease` (45s, longer than the longest gated call, so a probe that never reports its end does not block the endpoint for ever). A failed probe doubles the hold, up to `endpoint.HoldMax` (2 min, two VRouterTarget polls). A probe canceled by its caller lets the next call probe at once. Any Reached outcome, probe or not, ends the hold at once. A call that started before the hold and fails late does not move the hold.

**After an answer.** The record of the endpoint stays for `HoldMax` after the first answer, with its hold. A Failed call in that time continues the outage: the same start and cause, and the doubled hold. An endpoint that answers some requests and not others (for example every GET and no guest agent POST) so costs the worker whose requests it does not answer one request timeout per hold: after each hold a probe that it answers lets the next call through, that call waits its full timeout and fails, and the hold doubles (15s, 30s, 1 min, then 2 min). It does not restart at `HoldInitial`, and the report of a config keeps its text. An answer ends the hold only for a call that began after the failure that set or continued it, so a fast call that was in flight when a slow one failed does not end the hold at once; the next probe begins after that failure, so the rule keeps a recovered endpoint held for at most one hold. After `HoldMax` without a failure, the record is dropped, and a later failure starts a new outage.

**Who probes.** Only the pollers probe: the VRouterTarget controller (each poll of a target calls `IsVMRunning` on the same endpoint as its configs: the Proxmox endpoints of the cluster, the remote API server of the kubeconfig, the daemon address) and the ProxmoxCluster controller (its sync). They set `provider.Options.EndpointProbes`, or call the API directly. The VRouterConfig controller does not: its providers are built without probes, and its calls to a held endpoint fail at once also after the hold, until a poller's probe gets an answer. The remote KubeVirt clients are shared by the controllers, so the choice travels in the context of each request (`endpoint.WithoutProbes`); the API discovery of a remote client sends requests with a context of its own, so a provider without probes checks the endpoint state (`Registry.Check`) before each call. The first call that finds an endpoint dead may come from any controller, the VRouterConfig controller too: it costs that worker one timeout (at most 10s to connect, or the request timeout on a connection), once per outage. The VRouterConfig worker, which dispatches the configurations, never waits for a held endpoint after that.

**Record lifetime.** An endpoint that answers has no record, except for `HoldMax` after its first answer. The record of an endpoint that no call asked for in `endpoint.RecordIdleTTL` (1h, far longer than `HoldMax`) is dropped at a later `Begin` (at most once per 10 min), as the keys come from user input (cluster endpoints, kubeconfig servers, daemon addresses). A dropped record costs one timeout if the endpoint is used again and is still dead.

The error names the endpoint, the start of the outage (`Since`, fixed for the outage), its cause (`Cause`) and the retry time (`RetryAt`), and wraps the error of the call that did not reach it; for a call that the gate did not send, `Skipped()` is true. The cause is the one of the first failed call of the outage, from a fixed set of short texts without addresses: "connection refused", "connection reset", "no such host", "name lookup failed", "name lookup timed out", "no route to host", "network is unreachable", "TLS handshake timeout", "connection timed out", "no connection within 10s" (the connection bound, or a shorter request timeout before a connection), "no answer within 30s" (the request timeout on a connection), "no answer within 5s" (daemon `IsConnected`), or "no answer". It does not change during the outage, so a status message that carries it is written once. `errors.Is(err, endpoint.ErrUnreachable)` is true for it.

**Logs.** One info line when an endpoint is held, also when a failure after an answer continues the outage ("endpoint unreachable; calls to it fail at once until it answers a probe", with `downSince`, `cause` and `stage`); one per failed probe ("endpoint probe failed; ...", with the cause of the outage and the `probeCause` of the probe); and one when it answers again ("endpoint reachable again", with `downFor`). `stage` lists the steps of the connection set-up that the failed HTTP request reached, each with its time from the start of the request ("lookup done", "connect done", "TLS started", "TLS done", "reused connection", "failed" for a step that failed; "no stage done" when none ended; "not traced" for a gRPC call), so the line tells a slow name lookup from a slow TCP connect or TLS handshake. It is only in this line, not in the error or a status. A held call logs per object only at debug level (`-v=1`).

**Controllers.** VRouterConfigController (§7.2) waits without an error and without a judgment of an apply in flight, and checks again every `endpointRecheckInterval` (15s: a skipped reconcile sends nothing, so a short fixed interval bounds how late a config continues after a probe got an answer); VRouterTargetController (§7.6) keeps `vmRunning` and polls again at the retry time, at most 60s later; ProxmoxClusterController (§7.3) reports reason `EndpointUnreachable`, and marks the targets stopped only after a request that it sent failed, not after a sync that the gate skipped. No controller returns the error to the manager, so the rate limiter does not back off: a config is reconciled again at most `HoldMax`, one probe and one recheck after its endpoint answers. Any outcome that is not an `*endpoint.UnreachableError`, an error answer too (HTTP 401 or 5xx, a 403 of a remote API server, a gRPC error status of the daemon), removes the EndpointUnreachable report of a config, before the error is returned, and a sync with such an answer replaces the reason of the ProxmoxCluster. A config whose VM status answers removes the report only after the readiness check, so a report that the check finds again is not written twice.

**Known limits.**

- Each dead endpoint costs the VRouterTarget (or ProxmoxCluster) worker up to one connection bound (10s), or one request timeout on a connection, per hold. With many dead endpoints at once, the target worker spends up to one such wait per dead endpoint per hold, and the polls of targets behind working endpoints wait for them.
- An endpoint behind a proxy that accepts every connection and resets it after the request was sent (plain HTTP) is not held: each call fails at once with the reset as a plain error, and no report is written. Over HTTPS the reset ends the TLS handshake before a connection exists, so the endpoint is held with the cause "connection reset".
- With a proxy URL (from the environment of the operator), the WebSocket dialer of a remote pod exec reports its connection once the tunnel through the proxy is open, before the TLS handshake to the API server, so the connection bound does not cover that handshake: a server behind the proxy that never completes it costs the 30s exec deadline, and the call is not held. An HTTP request reports its connection only after that handshake, so the bound covers it.
- With several Proxmox endpoints, the provider tries them in order and stops at the first that answers: a held second endpoint is probed only when the first one fails, so its record stays until then or until `RecordIdleTTL`.

---

## 3. CRD Design

### 3.1 VRouterTemplate

Defines config generation logic using Go `text/template` syntax with sprig FuncMap.

```yaml
apiVersion: vrouter.kojuro.date/v1
kind: VRouterTemplate
metadata:
  name: bgp-router
spec:
  config: |               # hierarchical config, optional
    protocols {
      bgp {{ .asn }} {
        parameters {
          router-id {{ .routerId }}
        }
      }
    }
  commands: |             # set commands, optional
    set protocols bgp {{ .asn }} parameters router-id {{ .routerId }}
    set protocols bgp {{ .asn }} neighbor {{ .peerIp }} remote-as {{ .peerAsn }}
    {{ range .neighbors }}
    set protocols bgp {{ $.asn }} neighbor {{ .ip }} remote-as {{ .remoteAs }}
    {{ end }}
```

- `config` and `commands` can coexist; during apply, config is applied first, then commands
- Template engine uses `text/template` + sprig, supporting `range`, `default`, `has`, etc.

---

### 3.2 VRouterTarget

Defines target VMs by exact name, provider configuration, and associated params. Can be reused across Bindings.

```yaml
apiVersion: vrouter.kojuro.date/v1
kind: VRouterTarget
metadata:
  name: site-a-routers
spec:
  provider:
    type: kubevirt          # kubevirt (default) | proxmox | vrouter-daemon
    kubevirt:
      name: vyos-router-a
      namespace: production
      # kubeconfig:           # experimental; optional; omitted = the operator's own cluster
      #   secretRef:          # Secret in this VRouterTarget's namespace
      #     name: remote-cluster-kubeconfig
      #     key: kubeconfig
    # --- Proxmox VE example ---
    # type: proxmox
    # proxmox:
    #   vmid: 100
    #   clusterRef:                    # references a ProxmoxCluster resource
    #     name: pve-cluster
    #     namespace: default           # optional; if set, must equal this VRouterTarget's own
    #                                  # namespace — cross-namespace references are rejected
    # --- vrouter-daemon example (bare metal or any VM) ---
    # type: vrouter-daemon
    # daemon:
    #   address: "vrouter-daemon.vrouter-system.svc:50052"  # gRPC ControlService endpoint
    #   agentID: "router-a"                                  # target router agent identifier
  params:                 # arbitrary structure (x-kubernetes-preserve-unknown-fields)
    asn: 65001
    routerId: "10.0.0.1"
    neighbors:
      - ip: "10.0.0.2"
        remoteAs: 65002
        description: "upstream-a"
      - ip: "10.0.0.3"
        remoteAs: 65003
        description: "upstream-b"
    addressFamilies:
      ipv4:
        unicast: true
        redistribute:
          - connected
          - static
```

- `provider.type` defaults to `kubevirt` if omitted
- For KubeVirt, `kubevirt.name` identifies the VM; `kubevirt.namespace` defaults to this VRouterTarget's own namespace if omitted; without `kubeconfig`, a value set must equal this VRouterTarget's own namespace (the validating webhook rejects any other namespace, see §6.2); defaults to same cluster; optionally `kubevirt.kubeconfig.secretRef` selects a remote KubeVirt cluster through a kubeconfig stored in a Secret in this VRouterTarget's namespace. With `kubeconfig` set, `kubevirt.namespace` names a namespace in the remote cluster. See §9.6 for the kubeconfig rules and §8 for the permissions the remote identity needs
- For Proxmox, `proxmox.vmid` identifies the VM; `clusterRef` references a ProxmoxCluster resource
- For vrouter-daemon, `daemon.address` (gRPC endpoint) and `daemon.agentID` identify the target router agent; see README.md for deployment details
- **Same-namespace-only references**: `proxmox.clusterRef.namespace`, if set, must equal the VRouterTarget's own namespace. The validating webhook rejects a `clusterRef` pointing at a different namespace — see §6.2 for the full same-namespace policy and why it exists. A target that still has such a reference (webhooks off, or admitted before the rule) is not used: it shows `status.conditions` Ready=False with reason `UnresolvedReference` (§7.6), and its VRouterConfigs are not applied (§7.2).
- `params` uses `x-kubernetes-preserve-unknown-fields: true`; stored as `apiextensionsv1.JSON` in Go
- Short names: `vrt`, `vroutertarget`

---

### 3.3 VRouterBinding

Combines an ordered list of templates with multiple targets, providing common params (lowest priority).

```yaml
apiVersion: vrouter.kojuro.date/v1
kind: VRouterBinding
metadata:
  name: bgp-binding
spec:
  templateRefs:             # ordered list; later templates' config/commands appended after earlier ones
    - name: base-config
    - name: bgp-router
  paramsRefs:               # ordered list; later entries override earlier ones; see §3.6/§4.1
    - name: site-defaults
    - name: subnet-params
  save: true              # persist config after commit, default: true
  params:                 # common, overrides all paramsRefs; still overridden by target.params
    ntpServer: "10.0.0.1"
    dnsServer: "8.8.8.8"
  targetRefs:
    - name: site-a-routers
    - name: site-b-routers
  rollout:                  # optional; absent/empty/unset mode = Disabled (today's write-all-at-once behavior)
    mode: WaitForApplied    # Disabled (default) | WaitForApplied | FixedInterval — see §7.1
    pollInterval: 10s
    waitAfterApplied: 60s
status:
  rollout:                  # serial rollout frontier, maintained by BindingController; only
    lastUpdatedTarget: site-a-routers   # meaningful when spec.rollout.mode is not Disabled
    lastUpdateTime: "2026-07-16T00:00:00Z"
```

> **Backward compatibility**: The deprecated `templateRef` field (singular, optional) is still accepted. If set, it is prepended to `templateRefs` as the highest-priority (first) template.

- `paramsRefs` is an ordered, optional list of `VRouterParams` objects (§3.6) to merge as the lowest-priority params layer: later entries override earlier ones, and the fully-merged `paramsRefs` result is itself overridden by this binding's own `params`, which in turn is overridden by the target's `params` (§4.1). An empty or absent `paramsRefs` list is valid and simply contributes no extra layer.
- `rollout` optionally staggers binding-driven `VRouterConfig` writes across `targetRefs` instead of writing all of them in the same reconcile — see §7.1 "Rollout modes" for the full serial-walk model, and §9.3 for the Go types.

**Same-namespace-only references**: every entry in `templateRef`, `templateRefs`, `paramsRefs`, and `targetRefs` must resolve to an object in the VRouterBinding's own namespace. A `namespace` field left empty defaults to the binding's namespace (as usual); a `namespace` field set to any *other* namespace is rejected by the validating webhook. The BindingController enforces the same rule on every reconcile, so it also holds with the webhooks off and for a binding older than the rule: a binding with such a reference gets `Ready=False`, reason=`UnresolvedReference`, with a message that names the field, kind, name and namespace of the reference, and creates, changes and deletes none of its VRouterConfigs until the reference is fixed (§7.1). See §6.2 for the full policy.

Short names: `vrb`, `vrouterbinding`

---

### 3.4 ProxmoxCluster

Holds Proxmox VE cluster credentials and endpoint configuration. Shared across multiple `VRouterTarget` resources that reference the same cluster.

```yaml
apiVersion: vrouter.kojuro.date/v1
kind: ProxmoxCluster
metadata:
  name: pve-cluster
spec:
  endpoints:                         # tried in order until one responds
    - "https://pve1.example.com:8006"
    - "https://pve2.example.com:8006"
  credentialsRef:
    name: proxmox-credentials        # Secret containing api-token-id + api-token-secret
  insecureSkipTLSVerify: false
  syncInterval: 60s                  # how often to poll /cluster/resources
  checkGuestUptime: true             # enable guest-agent uptime check for soft-reboot detection (default: true)
status:
  lastSyncTime: "2026-01-01T00:00:00Z"     # last successful poll
  lastAttemptTime: "2026-01-01T00:00:00Z"  # start of the last poll, successful or not
  conditions: []
```

- `endpoints`: multiple endpoints supported for HA Proxmox clusters; each request tries them in order. Must be non-empty; the validating webhook rejects `endpoints: []` (see §6.2).
- `credentialsRef`: references a Secret with keys `api-token-id` and `api-token-secret`. `credentialsRef.name` must be non-empty.
- `syncInterval`: controls poll frequency for node tracking (default: 60s). Must be greater than zero — a non-positive value would otherwise make the controller hot-poll the Proxmox API every reconcile.
- `checkGuestUptime`: when true (default), queries `/proc/uptime` via QGA to detect guest-initiated reboots that don't restart the QEMU process. This is a pointer bool (`*bool`): leaving the field unset defaults to `true`, and an explicit `checkGuestUptime: false` is honored and disables the guest-agent uptime check (see §9.9 ProxmoxCluster Types).
- Short names: `pxc`, `proxmoxcluster`

---

### 3.5 VRouterConfig (Generated / Direct)

The final artifact. Can be auto-generated by BindingController (ownerRef + labels → Binding) or created directly by the user (inline config). The BindingController writes and deletes only the VRouterConfigs whose controller owner reference names the binding by UID, or names an earlier binding of the same name, which it takes over (§7.1 "Configs that the binding does not control"); a VRouterConfig that a user creates with a name the binding generates is left alone and blocks that target of the binding.

```yaml
apiVersion: vrouter.kojuro.date/v1
kind: VRouterConfig
metadata:
  name: bgp-binding.site-a-routers  # {binding-name}.{targetRef.name}
  labels:                             # for listing/filtering by controller
    vrouter.kojuro.date/binding: bgp-binding
    vrouter.kojuro.date/target: site-a-routers
  ownerReferences:                    # for cascade delete when binding is removed
    - apiVersion: vrouter.kojuro.date/v1
      kind: VRouterBinding
      name: bgp-binding
      uid: xxxxxxxx-xxxx-xxxx-xxxx   # auto-filled by controllerutil.SetControllerReference()
      controller: true
      blockOwnerDeletion: true
spec:
  targetRef:                        # references the VRouterTarget
    name: site-a-routers
  save: true              # persist config after commit, default: true
  config: |               # rendered, optional
    protocols {
      bgp 65001 {
        parameters {
          router-id 10.0.0.1
        }
      }
    }
  commands: |             # rendered, optional
    set protocols bgp 65001 parameters router-id 10.0.0.1
    set protocols bgp 65001 neighbor 10.0.0.2 remote-as 65002
status:
  phase: Applied          # Pending / Applying / Applied / Failed
  execPID: 0              # QGA guest-exec PID, tracked during Applying phase
  lastAppliedTime: "2026-01-01T00:00:00Z"
  observedGeneration: 1
  message: ""
```

Short names: `vrc`, `vrouterconfig`

**One VRouterConfig per VRouterTarget.** Only one VRouterConfig is applied to a VRouterTarget: the oldest one (§7.2 "One VRouterConfig per target"). Every other VRouterConfig of that target stays `Pending` with `Applied=False`, reason=`TargetConflict`, and is never sent to the router. Two bindings that list the same target, or a binding and a direct VRouterConfig for the same target, produce such a conflict. The `kubectl get vrc` column `Reason` shows the reason of the `Applied` condition.

---

### 3.6 VRouterParams

Holds a reusable, schemaless block of `params` that one or more `VRouterBinding` objects can merge in via `spec.paramsRefs` (§3.3). Has no status subresource — it is a pure data object.

```yaml
apiVersion: vrouter.kojuro.date/v1
kind: VRouterParams
metadata:
  name: subnet-params
spec:
  params:                 # arbitrary structure (x-kubernetes-preserve-unknown-fields), same shape as target.params
    subnetGateway: "192.168.1.1"
```

- `params` uses `x-kubernetes-preserve-unknown-fields: true` (schemaless), stored as `apiextensionsv1.JSON` in Go — identical treatment to `VRouterTarget.spec.params` and `VRouterBinding.spec.params`
- Referenced only by `VRouterBinding.spec.paramsRefs`, same-namespace only (§3.3, §6.2); no other CRD references a VRouterParams
- Cannot be deleted while any VRouterBinding in the same namespace still references it via `paramsRefs` — see §6.2
- Short names: `vrtp`, `vrouterparams`

---

## 4. Params Merge Design

### 4.1 Priority Order

| Priority | Source | Description |
|----------|--------|-------------|
| 1 (lowest) | `paramsRefs` (in list order) | Ordered list of `VRouterParams` (§3.6) resolved by BindingController; later entries override earlier ones |
| 2 | `binding.params` | Common base, shared across all targets; overrides the merged `paramsRefs` result |
| 3 (highest) | `target.params` | Overrides both `binding.params` and `paramsRefs` |

BindingController's `onChange` builds the layer list in exactly this order — `paramsRefs` (as resolved, in `spec.paramsRefs` list order), then `binding.Params`, then `target.Params` — and folds them with `MergeParamsLayers` (§4.2), so `target.params` always wins overall, matching the pre-`paramsRefs` behavior when `paramsRefs` is empty.

### 4.2 Deep Merge Implementation

Uses `dario.cat/mergo` for deep merge.

```go
func mergeParams(base, override apiextensionsv1.JSON) (map[string]interface{}, error) {
    var baseMap, overMap map[string]interface{}

    d1 := json.NewDecoder(bytes.NewReader(base.Raw))
    d1.UseNumber()   // avoid numbers being converted to float64
    d1.Decode(&baseMap)

    d2 := json.NewDecoder(bytes.NewReader(override.Raw))
    d2.UseNumber()
    d2.Decode(&overMap)

    mergo.Merge(&baseMap, overMap,
        mergo.WithOverride,
        mergo.WithOverrideEmptySlice,
    )
    return baseMap, nil
}
```

`MergeParamsLayers(layers ...apiextensionsv1.JSON)` (`internal/template/render.go`) extends this to more than two layers: it folds an ordered list into a single map by repeatedly calling `MergeParams` — the first layer is the base, and each subsequent layer overrides the accumulated result so far, so the last layer given has the highest priority overall (an empty layer list returns an empty map). It does not change `MergeParams`' own two-arg signature or semantics; each fold step re-encodes the running result as JSON and is just another `MergeParams` call. BindingController's `onChange` calls it with `paramsRefs` (in list order) followed by `binding.Params` then `target.Params`, producing the 3-layer priority order in §4.1.

### 4.3 Merge Semantics

`mergo.WithOverride` is a *presence*-based merge, not a *truthiness*-based one: whether a key wins is decided by whether it is present in the override JSON, not by whether its decoded value is Go's zero value.

| Case | Behavior |
|------|----------|
| scalar override scalar | Override replaces base, **including when the override value is a zero value** (`false`, `""`, `0`). `mergo.WithOverride` only special-cases *nil* interface values, not JSON zero values — once `override.params` is decoded into a `map[string]interface{}`, `false`/`""`/`0` are ordinary non-nil values and always win. |
| map override map | mergo recursive merge |
| slice override slice, non-empty | Direct replacement (no append) |
| slice override slice, override is `[]` (present but empty) | Also replaces the base slice — `mergo.WithOverrideEmptySlice` is set specifically so an empty override list clears the base list instead of being ignored. |
| key entirely absent from the override JSON | Keeps base value — only keys that are present in the decoded override map participate in the merge. |

**Practical consequence**: there is no way to distinguish "the override explicitly set this key to false/empty/zero" from "the override didn't mention this key" once the override JSON has been decoded — both look the same to mergo except for the "is the key present at all" check above. A `target.params` (or `binding.params`) block that merely *mentions* a key, even with a zero value, silently overrides a truthy base default (e.g. a template's `firewall.enabled: true` can be turned off by a target that sets `firewall.enabled: false`, but also by any override value that happens to decode to `false`/`""`/`0`). This is intentional, pinned behavior — not a bug — and is covered by characterization tests. Template and target authors who need "leave this key alone" semantics must omit the key entirely from `params`, not set it to its zero value. These per-pair semantics apply at every fold step of `MergeParamsLayers` (§4.2), not only to a single two-layer merge — e.g. a `paramsRefs` entry that merely mentions a key with a zero value can silently override an earlier `paramsRefs` entry's truthy value, exactly as `target.params` can override `binding.params`.

---

## 5. Template Engine

### 5.1 Configuration

```go
import "github.com/tjjh89017/vrouter-operator/internal/template"

// Render parses templateStr with template.Funcs() (sprig's TxtFuncMap with
// the changes below) and executes it into a writer that fails past
// template.MaxRenderedBytes.
out, err := template.Render(templateStr, data)
```

**Function denylist**: templates render inside the operator process, with its permissions and its CPU and memory, so the full sprig function map is not exposed as-is. These functions are removed before parsing:

- `env`, `expandenv`, `getHostByName`: an unrestricted template could otherwise read the operator pod's environment (potentially including injected secrets/tokens) via `{{ env "X" }}`/`{{ expandenv "$X" }}`, or trigger arbitrary DNS lookups via `getHostByName`.
- `genPrivateKey`, `genCA`, `genCAWithKey`, `genSelfSignedCert`, `genSelfSignedCertWithKey`, `genSignedCert`, `genSignedCertWithKey`, `buildCustomCert`, `bcrypt`, `htpasswd`, `derivePassword`, `encryptAES`, `decryptAES`: key generation, password hashing and `derivePassword` (scrypt) cost seconds of CPU or tens of MiB of memory per call, so a template with many calls stalls the operator. `buildCustomCert` only builds the CA argument of `genSignedCert`, and the AES functions go with them; a router configuration has no use for any of them.

This filtered function map is the single source of truth for both controller-side rendering and the VRouterTemplate validating webhook's admission-time syntax check (§6.2), so a template calling a removed function is rejected at admission with `function "<name>" not defined` instead of only failing later at reconcile.

**Bounds**: a render fails with a clear error instead of exhausting the operator's memory:

- **Output**: one render (one `config` or `commands` field of one template for one target) writes at most `MaxRenderedBytes` = 1 MiB. The write that would pass it fails the render with `rendered output passes the limit of 1048576 bytes`. The rendered text is stored in a VRouterConfig, and the API server refuses an object above its request limit (etcd stores at most about 1.5 MiB per object by default), so a longer render could never be applied. The vrouter-daemon provider could take about 4 MiB over gRPC (§7.5), but it gets its text from the same object, so this limit applies to it too; the KubeVirt and Proxmox providers take an apply script of at most 256 KiB.
- **Sum of one binding reconcile**: the BindingController renders every target times every template times `config` and `commands`, and keeps all texts until it writes. `MaxBindingRenderBytes` = 16 MiB bounds their sum, well below the 128 MiB memory limit that the chart sets. The write that passes it stops the render at once; the binding gets `Ready=False`, reason `ReconcileError`, with a message that names the template, the target and `rendered output of this binding passes the limit of 16777216 bytes in total`, writes nothing, and retries with backoff like any render error. A single VRouterConfig that joins several renders can still pass the object size limit of the API server; that write then fails.
- **`repeat`, `indent`, `nindent`, `randAlphaNum`, `randAlpha`, `randAscii`, `randNumeric`, `randBytes`**: a result longer than 1 MiB (the count of `repeat` times the length of its string; the spaces of `indent` times the number of lines, plus the input; the base64 text of `randBytes`, 4 characters per 3 bytes, so at most 786432 bytes) fails the render before it is built. Such a value could never reach the output. A negative count fails too (sprig panics on it).
- **`until`, `untilStep`, `seq`**: a list of more than 65536 elements fails the render before it is built. 65536 covers every 16-bit range that a router configuration iterates over, such as all port numbers or all VLAN IDs. Sprig v3.3.0 bounds none of these functions; its `untilStep` also loops without end when the loop variable overflows near the end of the int range, and the bounded form counts the elements first, so it cannot.

The bounded forms give the same result as sprig below the limits. **Not bounded**, on purpose:

- CPU time. A template can loop for a long time without output, for example two nested `range until 65536` (4 billion steps). `text/template` has no step counter and `Execute` takes no context, so the render cannot be stopped from outside; a timeout around it would leave the goroutine running. Such a template stalls the binding reconcile that renders it.
- Values built by composition. Each function result is bounded by its inputs, but a chain can grow a value step by step, for example `printf "%s%s" $x $x` or `replace "a" $big $big` in a loop. Bounding this would need a size check in every function, the `text/template` builtins included.

Only the author of a VRouterTemplate can write such a template; the pod memory limit of the operator stays the last bound.

**Values that change at every render**: `now`, `date`/`dateInZone` of `now`, `htmlDate`, `ago`, `randAlphaNum`, `randAlpha`, `randAscii`, `randNumeric`, `randBytes`, `randInt`, `shuffle` and `uuidv4` stay available, but each render gives a new value. A template that uses one of them produces a new configuration at every render, so the binding writes a new VRouterConfig spec and the router applies the configuration again at every reconcile of the binding: any change of the binding, its templates, params or targets, every controller restart, and every requeue of a rollout (`pollInterval`, `waitInterval`). Pass such a value through `params` instead when it must stay the same.

### 5.2 Common sprig Functions

The function set is sprig v3's `TxtFuncMap()` minus the denylist in §5.1, with the bounded forms of §5.1. Note that `required` and `toYaml` are **not** available — those are Helm-specific additions, not sprig functions, and are not implemented by this operator.

| Function | Purpose | Example |
|----------|---------|---------|
| `default` | Default value | `{{ default "8.8.8.8" .dnsServer }}` |
| `has` | Check if list contains a value | `{{ has "connected" .redistribute }}` |
| `range` | Go template built-in | `{{ range .neighbors }}...{{ end }}` |

---

## 6. Webhooks

### 6.1 Defaulting Webhook

No defaulting logic is currently needed; field-level defaults are handled by kubebuilder markers (`+kubebuilder:default=...`).

### 6.2 Validating Webhook

Performs cross-field validation and reference checks that kubebuilder JSON schema markers cannot express:

| Resource | Validation |
|----------|------------|
| VRouterTarget | `provider.kubevirt` (with non-empty `name`) must be set when `type=kubevirt`; if `provider.kubevirt.kubeconfig` is set, `kubeconfig.secretRef.name` and `kubeconfig.secretRef.key` must be non-empty (the webhook does not check that the Secret exists or parse the kubeconfig; the provider does that at reconcile time, §9.6.1); `provider.proxmox` must be set when `type=proxmox`; `provider.daemon` (with non-empty `address` and `agentID`) must be set when `type=vrouter-daemon`; on create, `metadata.name` must be at most 63 characters, because a binding writes it as a label value of the VRouterConfig it generates; for Proxmox, `clusterRef.name` is mandatory and `clusterRef.namespace`, if set, must equal the VRouterTarget's own namespace (cross-namespace references are rejected); for KubeVirt without `kubeconfig`, `kubevirt.namespace`, if set, must equal the VRouterTarget's own namespace (with `kubeconfig` it names a namespace of the remote cluster and is not restricted). On **delete**, rejected if any VRouterBinding's `targetRefs` or any VRouterConfig's `targetRef` in the same namespace still resolves to this VRouterTarget (error names one referencing object and, if more exist, how many others) — VRouterTarget and VRouterParams (below) are the only two CRDs in this table whose webhooks register the `delete` verb. This check fails closed: a `List` error on either kind blocks the deletion rather than letting it through, and a referencing object that is itself already terminating (non-nil `deletionTimestamp`) still counts as a blocker until its own finalizer is removed |
| VRouterConfig | `spec.targetRef` must resolve to an existing VRouterTarget; `spec.targetRef.namespace`, if set, must equal the VRouterConfig's own namespace (cross-namespace references are rejected). VRouterConfig does **not** carry its own `provider` block, so there is no provider cross-field validation here — only the targetRef checks above. On create, and on an update that changes `spec.targetRef`, an admission **warning** (never a rejection) names another VRouterConfig that already uses the same target, and says which of the two is applied by the controller order (older `creationTimestamp`, then namespace, then name; a new config counts as the youngest) (§7.2 "One VRouterConfig per target"). On create, and on an update that changes `save` or `spec.targetRef`, `save: false` with a target whose provider type is `vrouter-daemon` gives an admission **warning** (never a rejection) that `save: false` has no effect for this provider: the vrouter-daemon agent always saves the configuration. A target that the webhook cannot read gives no warning. An update that changes neither gives no warning, because controller-runtime logs every API warning and the operator's own writes (a finalizer, a generated config) would add a log line each time. |
| VRouterBinding | `spec.targetRefs` must not be empty; at least one of `spec.templateRef` (deprecated) or `spec.templateRefs` must be set; every entry in `spec.templateRef`, `spec.templateRefs[]`, `spec.paramsRefs[]`, and `spec.targetRefs[]` must resolve to an existing object, and each entry's `namespace`, if set, must equal the VRouterBinding's own namespace (cross-namespace references are rejected); `spec.paramsRefs` is optional — an empty or absent list is valid and simply skips this check. `spec.rollout` (§7.1): a nil `rollout`, an empty `rollout: {}`, or an explicit `mode: Disabled` skip every check below entirely — an otherwise-invalid Disabled rollout must never block a create/update. Only the fields belonging to the *selected* mode are checked; fields belonging to the other mode are ignored regardless of their value. `mode: FixedInterval` requires `waitInterval` greater than zero; `mode: WaitForApplied` requires `pollInterval` greater than zero (the BindingController uses the default of 10s for a value that is not positive, §7.1, so the webhook rejects such a value instead of accepting a number that is not used) and `waitAfterApplied` not negative (zero is valid; both default). A Go client that leaves `pollInterval` out of a `RolloutSpec` still sends `0s` (`metav1.Duration` is a struct, which `omitempty` does not drop), so it must set the field. On create, `metadata.name` and the name of every `spec.targetRefs` entry must be at most 63 characters; on update, only a `targetRefs` entry that the update adds is checked. The binding controller writes both names as label values of the generated VRouterConfig (`vrouter.kojuro.date/binding`, `vrouter.kojuro.date/target`), and a label value is at most 63 characters; the generated name `<binding>.<target>` is then at most 127 characters, far below the 253 of an object name. On create, and on an update for each `targetRefs` entry that the update adds, an admission **warning** (never a rejection) is returned for an entry that a VRouterConfig not owned by this binding already uses (that older config stays applied, so the config of this binding for the target is not applied), or else that another VRouterBinding of the namespace also lists (neutral: the configs of both bindings may not exist yet, so the webhook does not say which one is applied) (§7.2 "One VRouterConfig per target"). On create, and on an update that changes `save` or `targetRefs`, `save: false` gives the `vrouter-daemon` warning of VRouterConfig (above) for each target of `targetRefs` whose provider type is `vrouter-daemon` |
| VRouterTemplate | `spec.config` and `spec.commands`, when set, must each parse as valid Go `text/template` syntax (parsed with the same sprig FuncMap used at render time — see §5.1); a syntax error, or a call of a function that §5.1 removes (the error names it), is rejected at admission instead of surfacing later as a render failure. The bounds of §5.1 apply at render time only |
| ProxmoxCluster | `spec.endpoints` must be non-empty, and no entry may be an empty string; `spec.syncInterval` must be greater than zero; `spec.credentialsRef.name` must be non-empty |
| VRouterParams | `ValidateCreate`/`ValidateUpdate` are no-ops — the schemaless `params` block has no cross-field constraints to check. On **delete**, rejected if any VRouterBinding's `spec.paramsRefs` in the same namespace still resolves to this VRouterParams (error names one referencing binding and, if more exist, how many others); unlike VRouterTarget, no other CRD references a VRouterParams, so only bindings are checked. This check fails closed the same way as VRouterTarget's delete check above (a `List` error blocks the deletion) |

For VRouterTarget, VRouterConfig, VRouterBinding, and ProxmoxCluster, the entire table of checks above (not just the reference-existence and cross-namespace checks) is skipped during `ValidateUpdate` once the object already has a non-nil `deletionTimestamp`. This matters for the finalizer-removal update that every controller's `onDelete` performs (see §7): without the skip, a spec that is now stale — a deleted reference, a pre-existing cross-namespace reference (see the upgrade caveat below), or even a plain presence check such as `kubevirt.name` or `credentialsRef.name` being empty — would make that final update fail admission and deadlock deletion.

The target-conflict checks are warnings and not rejections on purpose: the webhooks can be off, the VRouterConfigs of a binding are written by the controller and not by the user, the webhook reads the informer cache, which can lag, and a rejection would also block valid objects (for example a binding that replaces another one while the old one is still being deleted). The VRouterConfig controller is the only enforcement of the rule.

Webhooks are disabled when `ENABLE_WEBHOOKS=false` (env var, checked in `cmd/main.go`). This is for a local run of the manager outside a cluster only. The Helm chart and the kustomize manifests always install both webhook configurations with `failurePolicy: Fail`, and the chart has no switch for them, so in a cluster install the API server would reject every create and update of the six CRDs.

#### Same-namespace-only references (standing policy)

`VRouterBinding.spec.templateRef` / `templateRefs` / `paramsRefs` / `targetRefs`, `VRouterConfig.spec.targetRef`, and `VRouterTarget.spec.provider.proxmox.clusterRef` may only reference objects in the same namespace as the referencing object. `VRouterTarget.spec.provider.kubevirt.namespace` without `kubevirt.kubeconfig` names a namespace of the operator's own cluster, so it follows the same rule: empty or equal to the VRouterTarget's own namespace. With `kubeconfig` it names a namespace of the remote cluster, where the kubeconfig's own identity sets what the operator may reach, so it is not restricted. `VRouterTarget.spec.provider.kubevirt.kubeconfig.secretRef` has no `namespace` field at all: its Secret is always read from the VRouterTarget's own namespace. If a reference's `namespace` field is left empty it resolves to the referencing object's own namespace (via `ResolveNamespace`, unchanged); if it is set to any *other* namespace, the validating webhook rejects the create/update.

This is a **deliberate, standing design decision**, not a temporary limitation to be lifted later. Allowing an object in one namespace to reference credentials or targets in another namespace — with no authorization check beyond "the name resolves to something" — lets a tenant who can only create objects in their own namespace borrow another namespace's Proxmox API credentials or bind to another namespace's routers, and QGA `guest-exec` reaches the guest as root. Rejecting cross-namespace references at admission closes this confused-deputy path for every object that is created or changed while the webhook runs, at the cost of not supporting shared credentials across namespaces. For a VRouterBinding the BindingController refuses a cross-namespace reference too (§3.3, §7.1), so a binding cannot use one even with the webhooks off. The controllers refuse `VRouterConfig.spec.targetRef` and `VRouterTarget.spec.provider.proxmox.clusterRef` to another namespace too: such a VRouterConfig is not applied (`Applied=False`, reason `UnresolvedReference`, §7.2), and such a VRouterTarget is not polled (Ready=False, reason `UnresolvedReference`, §7.6) and its VRouterConfigs are not applied. `VRouterTarget.spec.provider.kubevirt.namespace` without `kubeconfig` follows the same rule through the webhook and through `provider.New`, which refuses such a target (§9.6), so it cannot reach a VM of another namespace even with the webhooks off. The webhook does not close the path entirely: it can be off (`ENABLE_WEBHOOKS=false`), and objects admitted before a rule existed are not checked again (see the upgrade notes below).

If multiple namespaces need to target VMs on the same Proxmox cluster, co-locate a `ProxmoxCluster` (and the `Secret` it references via `credentialsRef`) in **each** namespace that needs it, rather than sharing one `ProxmoxCluster` across namespaces. This duplicates the endpoint/credential object but keeps every reference same-namespace and keeps the authorization boundary aligned with Kubernetes RBAC namespace boundaries.

> **Upgrade caveat**: enabling this webhook on an existing installation does not retroactively fix objects created before the webhook existed. The webhook only evaluates `ValidateCreate` and `ValidateUpdate`, so an existing object is not re-validated until the next time it is edited (or deleted and recreated). The controllers refuse such a reference instead. A `VRouterConfig` whose `targetRef` names another namespace is not applied (phase `Pending`, `Applied=False`, reason `UnresolvedReference`), and a `VRouterTarget` whose `clusterRef` names another namespace is not polled (Ready=False, reason `UnresolvedReference`) and its VRouterConfigs are not applied. A `VRouterBinding` with such a reference stops: the BindingController reports it as `Ready=False`, reason=`UnresolvedReference`, and creates, changes and deletes none of its VRouterConfigs; the configs it generated before stay as they are until the reference is fixed. Operators upgrading to a version with this webhook enabled should audit existing objects for cross-namespace references (non-empty `namespace` fields in `templateRef`/`templateRefs`/`paramsRefs`/`targetRefs`/`targetRef`/`clusterRef` that differ from the referencing object's own namespace) before relying on the same-namespace guarantee.

#### Upgrade from v1.3.2

These rules reject objects that v1.3.2 accepted. The webhook does not check an existing object again until its next update, which it then rejects; a removed template function and a template bound fail at the next render already. Check and fix these objects before the upgrade:

- **KubeVirt target in another namespace.** A VRouterTarget without `provider.kubevirt.kubeconfig` whose `provider.kubevirt.namespace` is set and differs from the VRouterTarget's own namespace is rejected. Such a target that exists stops working at once after the upgrade, also without an update and with the webhooks off: `provider.New` refuses it (`types.ErrInvalidTarget` of `internal/provider/types`), so no call reaches the VM. Its VRouterConfigs are no longer dispatched: each shows phase `Pending` and `Applied=False`, reason `UnresolvedReference`, with the error text, and its exec handle is dropped; the reconcile returns no error and is not retried until the target spec changes. The VRouterTarget shows `Ready=False`, reason `UnresolvedReference`, with the same text, and is not polled. Both reports go when the spec is fixed. Move the VRouterTarget (and its VRouterConfigs and VRouterBindings) into the namespace of the VM, or remove `kubevirt.namespace`. A remote target (with `kubeconfig`) is not affected.
- **References to another namespace in VRouterConfig and VRouterTarget.** v1.3.2 applied a VRouterConfig whose `spec.targetRef.namespace` names another namespace, and used a Proxmox VRouterTarget whose `provider.proxmox.clusterRef.namespace` names another namespace. The controllers now refuse both, also for objects admitted before the webhook rule or with the webhooks off: the VRouterConfig shows phase `Pending` with `Applied=False`, reason `UnresolvedReference`, and is not applied; the VRouterTarget shows Ready=False, reason `UnresolvedReference`, is not polled, and its VRouterConfigs are not applied. Such a VRouterConfig also no longer counts as the active config of its target. Move the object into the namespace of what it references, or co-locate a ProxmoxCluster and its Secret in the target's namespace.
- **Removed template functions.** A VRouterTemplate that calls `genPrivateKey`, `genCA`, `genCAWithKey`, `genSelfSignedCert`, `genSelfSignedCertWithKey`, `genSignedCert`, `genSignedCertWithKey`, `buildCustomCert`, `bcrypt`, `htpasswd`, `derivePassword`, `encryptAES` or `decryptAES` is rejected at its next create or update, and an existing one fails to render: the binding reports the render error and keeps the VRouterConfigs it wrote before. Remove the call; put a key, certificate or password hash that the router needs into `params`.
- **Rollout poll interval.** A VRouterBinding with `spec.rollout.mode: WaitForApplied` and `pollInterval: 0s` is rejected. Set a positive `pollInterval` (the default is 10s when the field is left out of the YAML).
- **Name length.** A new VRouterTarget or VRouterBinding with a name longer than 63 characters, and a VRouterBinding create or update that adds a `targetRefs` entry with such a name, are rejected. The binding controller could not write such a VRouterConfig anyway (an invalid label value), so this only moves the error to admission.
- **Helm chart: CRDs kept and `metrics-certs` removed.** The chart CRDs carry `helm.sh/resource-policy: keep`, so `helm uninstall` no longer deletes them. They keep the Helm release annotations, so a later install under another release name or namespace fails Helm's ownership check until the annotations are changed or the CRDs are deleted. The unused cert-manager Certificate `<release>-metrics-certs` is deleted at the chart upgrade; its Secret `metrics-server-cert` stays and can be deleted by hand.
- **VRouterConfigs that the binding does not control.** v1.3.2 deleted every VRouterConfig of the namespace with the label `vrouter.kojuro.date/binding=<binding>` whose name was not desired, and wrote over (and took over) a VRouterConfig with a generated name that had no controller owner reference. The binding now leaves such configs alone and reports `Ready=False`, reason=`ConfigNotControlled` (§7.1). A config that the binding generated keeps working: every released version set the controller owner reference on it, with one exception. `kubectl delete vrouterbinding <name> --cascade=orphan` removes the owner reference from the configs and leaves them; with v1.3.2 a new binding of the same name took them back without an apply, now it reports them. Recover with either way: delete the configs (the binding creates them again, and each router gets one apply), or set the controller owner reference of each config to the new binding (`apiVersion: vrouter.kojuro.date/v1`, `kind: VRouterBinding`, its `name` and `uid`, `controller: true`), and the binding takes them over without an apply. A binding that is deleted and created again, or restored from a backup, while its old configs still exist takes those configs over as with v1.3.2 (their controller is a binding of the same name that is gone). Before the upgrade, delete any hand-made VRouterConfig that has a name `<binding>.<target>` of an existing binding.
- **Template bounds.** A render whose output passes 1 MiB fails, and so does a `repeat`, `indent`, `nindent` or random string past 1 MiB and an `until`, `untilStep` or `seq` past 65536 elements. A binding whose renders of one reconcile pass 16 MiB together reports `Ready=False` and writes nothing (§5.1).

---

## 7. Controllers

### 7.1 BindingController

| Item | Description |
|------|-------------|
| Watch | VRouterBinding, VRouterTarget, VRouterTemplate, VRouterParams; VRouterConfig create, delete, start of deletion, `spec.targetRef` change and change of the controller owner reference (mapped to the bindings that own a VRouterConfig of the same target, for the `TargetConflict` report, and to the bindings of the namespace that generate a VRouterConfig of that name, for the `ConfigNotControlled` report and its end) |
| Output | VRouterConfig (ownerRef + labels → VRouterBinding) |
| Naming | `{binding-name}.{targetRef.name}` |
| Cleanup | Binding deleted → ownerRef cascade delete (K8s GC, background); targetRef removed → orphan cleanup of the configs with the binding label that the binding may write (see Ownership) |
| Ownership | The binding writes and deletes only the VRouterConfigs that it controls (controller owner reference with the binding's UID) or takes over (controller owner reference to an earlier binding of the same name). Any other VRouterConfig with a generated name is left alone and reported (`Ready=False`, reason `ConfigNotControlled`) |

> **Note on VRouterTemplate/VRouterParams reconcilers**: both are pure data objects consumed only via BindingController's watches above — their own reconcilers (`VRouterTemplateReconciler`, `VRouterParamsReconciler`) are no-ops that exist solely to satisfy manager registration (`SetupWithManager`) and unconditionally return `ctrl.Result{}, nil`; all actual reconciliation of their content happens here in BindingController.

Reconcile flow:

```
if DeletionTimestamp.IsZero():
    → ensure finalizer present (add if missing, requeue)
    → reconcileNormal (onChange)
else:
    → reconcileDelete (onDelete)
```

**reconcileNormal (onChange)**:

1. **Render** (`renderAll`): resolve the desired VRouterConfig spec for **every** target first, in `targetRefs` order, before any writes happen:
   - Refuse a reference (`templateRef`, `templateRefs`, `paramsRefs`, `targetRefs`) whose `namespace` names another namespace than the binding's own. The generated VRouterConfig lives in the binding's namespace and its `targetRef` carries the target name only, so a config rendered for a target of another namespace would apply to the target of the same name in the binding's namespace. The binding gets `Ready=False`, reason=`UnresolvedReference`, message e.g. `targetRefs[0] names VRouterTarget "r1" in namespace "other"; a VRouterBinding can reference objects only in its own namespace "default"`. Nothing else of this reconcile runs: no orphan cleanup, no write. The reconcile returns no error; a change of the binding queues it again.
   - Resolve effective template list via `effectiveTemplateRefs()` (deprecated `templateRef` prepended to `templateRefs`)
   - Lookup each template → get VRouterTemplate
   - Lookup each `paramsRefs` entry, in list order → get VRouterParams (optional; an empty or absent list is valid and contributes no extra params layer)
   - Lookup each `targetRef` → get VRouterTarget
   - **All or nothing**: when a referenced VRouterTemplate, VRouterParams or VRouterTarget does not exist (the webhook blocks the delete of a referenced VRouterTarget or VRouterParams, but it can be off, and nothing blocks the delete of a VRouterTemplate), the binding applies none of its targets rather than some of them: no VRouterConfig is created, changed or deleted as an orphan. The binding gets `Ready=False`, reason=`UnresolvedReference`, message e.g. `targetRefs[2] names VRouterTarget "site-c-routers", which does not exist in namespace "default"`. The reconcile returns no error and schedules no requeue: the watch on each of the three kinds queues the binding again when the object is created, and the next reconcile renders every target.
   - Merge params: `paramsRefs` (in list order) → `binding.params` → `target.params` (highest priority), via `MergeParamsLayers` (§4.1/§4.2)
   - Render and concatenate config/commands from templates in order
   - Each desired config carries: `ownerReference` → binding (for cascade delete via K8s GC), `vrouter.kojuro.date/binding` label → binding name, `vrouter.kojuro.date/target` label → target name, `targetRef` set to the VRouterTarget name
2. **Orphan cleanup** (`cleanupOrphans`): list the VRouterConfigs of the binding's namespace with label `vrouter.kojuro.date/binding={name}`, diff against the desired set from step 1, and delete each one that is not desired **and** that the binding may write: its controller owner reference names this binding by UID, or an earlier binding of the same name (see "Configs that the binding does not control" below). The label only narrows the list: a user can put it on a VRouterConfig of their own (or copy it from another cluster), and that config stays. Runs every reconcile, regardless of rollout mode or progress — deleting a VRouterConfig only removes the K8s object (its `onDelete` just drops the finalizer) and never triggers a commit on the router, so this is always safe mid-rollout.
3. **Mode dispatch** on `spec.rollout.mode` (`Disabled` is the zero value: an absent `rollout`, an empty `rollout: {}`, or an unset `mode` are all equivalent):
   - `mode: Disabled` — create/update every desired VRouterConfig in this single reconcile (today's pre-rollout behavior; this is the only mode that ever writes more than one config per reconcile). A desired VRouterConfig that exists and that the binding does not control (see "Configs that the binding does not control" below) is skipped, and the other configs are still written. Then: a config was skipped → `Ready=False`, reason=`ConfigNotControlled`; success → `Ready=True`, reason=`ReconcileSucceeded`; success, but a generated VRouterConfig is in conflict with an older VRouterConfig of the same target (§7.2 "One VRouterConfig per target") → `Ready=False`, reason=`TargetConflict`, message names the generated config, the target and the active config; any error → `Ready=False`, reason=`ReconcileError`, message=error string.
   - `mode: FixedInterval` / `mode: WaitForApplied` — hand off to the shared **rollout walk** (`runRollout`), described in "Rollout modes" below. The walk writes at most one VRouterConfig per reconcile and always ends by requeuing or completing; it never falls through to the Disabled write-all path.

> **Note on ownerReference**: Uses `controllerutil.SetControllerReference()` with `blockOwnerDeletion: true`. This ensures the binding stays in "Deleting" state (foreground delete) until all dependent VRouterConfigs are cleaned up, making it easier to debug deletion order and verify cleanup completion.

**Configs that the binding does not control.** The binding writes a VRouterConfig only when it creates it, when the config's controller owner reference names the binding by UID, or when it takes the config over. Every released version (v1.0.0 to v1.3.2) wrote its generated configs with `SetControllerReference`, so a config that the binding generated always carries the reference, also after an upgrade; `kubectl delete --cascade=orphan` of a binding is the exception (see "Upgrade from v1.3.2").

The binding **takes over** a config whose controller owner reference names a VRouterBinding of the same name and another UID: the binding was deleted and created again, or restored from a backup, before the garbage collector removed the old configs. Two bindings with one name cannot exist in a namespace at the same time, so that reference always names a binding that is gone, and a takeover cannot take the config from a live owner. The takeover sets the binding as controller (the old reference is replaced) and writes the config; when the spec already matches the render, only metadata changes, the generation stays the same, and the router gets no apply. Without the takeover the garbage collector would delete the config and the binding would create it again, one more apply per router. The race with the garbage collector cannot lose a config: the garbage collector reads the dependent, and deletes it with the preconditions UID **and** resourceVersion (`deleteObject` in `pkg/controller/garbagecollector/operations.go` of Kubernetes v1.37.0, the version of the envtest binaries); on a conflict it reads the object again and retries without the resourceVersion only when the owner references did not change; otherwise the item is classified again and the new owner is found. So either the takeover lands first and the delete fails, or the delete lands first and the binding creates the config again after its delete event (one apply). A config that is being deleted is not taken over; its delete event queues the binding.

A desired VRouterConfig that exists and that the binding may not write is not changed:

- (a) it has no controller owner reference: a user made it or copied it from another cluster, or `kubectl delete --cascade=orphan` of an earlier binding left it. The message gives both ways out: delete it (the binding creates it again; the router gets one apply), or set its controller owner reference to this binding (apiVersion, kind, name, uid and `controller: true` are named in the message), and the binding takes it over without an apply. Whether such a config with the binding label is taken over instead is one decision in the code (`takeOverConfigWithoutController`).
- (b) another kind controls it: delete it, or remove the label and create it again under another name.
- (b) another VRouterBinding controls it: the generated names collide (binding `a.b` with target `c` and binding `a` with target `b.c` both generate `a.b.c`). The message says to rename one of the two bindings; deleting the config only lets both bindings race for it. The first binding that created the config keeps it, and the other reports it; neither writes again, so they settle.

`SetControllerReference` alone compares the owner by group, kind and name and would add itself in case (a), so the binding checks the rule first. The check runs on the copy that the update would carry, so the update fails on a conflict if the config changed since. A create that fails with AlreadyExists (the cache had not seen the config of another writer) is the same refusal; the create event of that config queues the binding, and the next reconcile reads it from the cache and names the cause. The binding gets `Ready=False`, reason=`ConfigNotControlled`, message e.g. `VRouterConfig "b.t0" exists and is not controlled by this VRouterBinding: it is controlled by ConfigMap "keeper". The binding does not change it. Delete it, or remove the label vrouter.kojuro.date/binding from it and create it again under another name`. The reconcile returns no error and schedules no requeue, as for a target conflict: the VRouterConfig watch maps the delete of a config, and a change of its controller owner reference, to every binding of the namespace that generates a config of that name, so the next reconcile writes the binding's config. The operator writes the controller owner reference only when it creates or takes over a config, so this part of the watch adds no event to its normal writes.

**reconcileDelete (onDelete)**:

VRouterConfigs are owned by the binding via ownerRef, so K8s GC handles cascade deletion automatically. The controller simply removes the finalizer to unblock deletion (an `Update` of the binding, write `remove finalizer`).

**Writes of the binding.** The reconcile reads the binding from the informer cache. Every write of the binding is an `Update` that carries the `resourceVersion` of that copy: the finalizer (`add finalizer`, `remove finalizer`), the frontier stamp (`stamp rollout frontier`) and the `Ready` condition (write `set Ready <status> <reason>`). A write decided from a copy that is stale, or that changed since it was read (another status write, a spec change), is rejected with a conflict. The controller logs one info line (kind, object, write) and returns the conflict; controller-runtime also logs the returned error as "Reconciler error" (with a stack trace under the development logger that `cmd/main.go` sets). The manager queues the binding again, and the next reconcile decides again from a newer copy. None of these writes is a fact that would be lost: each one is decided again from the cache on the next reconcile, so none is retried on a newer copy. The `Ready` condition is written only when it differs from the condition in the copy: a poll of a halted rollout, or of a rollout that waits for every config to be `Applied`, makes no write when nothing changed. A copy that is stale can hide a change; the update event of the binding that brings the newer copy queues the binding again.

#### Rollout modes (spec.rollout)

An opt-in mechanism that staggers binding-driven `VRouterConfig` writes across `targetRefs`, one target at a time, instead of writing every generated config in the same reconcile. The invariant it establishes: **at any moment, at most one target's VRouterConfig is being written by the binding controller.**

```yaml
spec:
  rollout:
    mode: WaitForApplied        # Disabled (default) | WaitForApplied | FixedInterval
    pollInterval: 10s           # WaitForApplied: requeue interval while polling for Applied (default 10s)
    waitAfterApplied: 60s       # WaitForApplied: soak period after Applied before advancing (default 0s)
    waitInterval: 60s           # FixedInterval: fixed wait after each write; required (>0) for this mode
status:
  rollout:
    lastUpdatedTarget: site-a-routers
    lastUpdateTime: "2026-07-16T00:00:00Z"
```

- **`Disabled`** (the default) is the zero value: an absent `rollout`, an empty `rollout: {}`, or an unset `mode` are all equivalent and preserve pre-rollout behavior — no gating logic runs at all.
- **`FixedInterval`**: pure time-based stagger. Writes a target, waits `waitInterval`, writes the next — Applied/Failed status is ignored entirely, by definition (a Failed target does not stop this mode's rollout). `waitInterval` is the only gate of this mode. The webhook refuses a value that is not greater than 0s; when such a value gets past it (webhooks off, or an object older than the rule), the walk writes no VRouterConfig at all, not even the first: `Ready=False`, reason=`RolloutHalted`, message e.g. `spec.rollout.waitInterval is 0s; mode FixedInterval needs a waitInterval greater than 0s, so no VRouterConfig is written`. The reconcile schedules no requeue; a change of the binding queues it again.
- **`WaitForApplied`**: writes a target, then waits until its generated VRouterConfig reaches `Applied` **for the current generation** (§7.2's `Applied` condition, checked via `ObservedGeneration` so a stale `True` left over from before a re-render doesn't count), polling every `pollInterval`; once Applied, an additional `waitAfterApplied` soak (measured from the `Applied` condition's own `lastTransitionTime`, not the frontier stamp, so a slow apply doesn't shortchange the soak) elapses before advancing to the next target. Halts on any `Failed` generated config — see "Error handling" below. A `pollInterval` that is not greater than 0s counts as the default 10s: with 0s the wait for `Applied` would be zero, and the walk would write the next target at once. A negative `waitAfterApplied` counts as 0s: no soak, but the walk still waits for `Applied`.

**The serial walk ("update only the first mismatch per reconcile")**: every reconcile re-renders all targets and walks them in `targetRefs` order, comparing each desired spec against its existing generated VRouterConfig:

1. The first target whose desired spec differs from its existing VRouterConfig (or whose VRouterConfig doesn't exist yet) is the **first mismatch**. Before writing it, the **universal write gate** (below) must be satisfied. The walk then **stamps the frontier before writing** (write-ahead): `status.rollout` is set to `{lastUpdatedTarget: <target>, lastUpdateTime: now}` and `Ready` is set to `False`/`RolloutInProgress` (message e.g. `2/5 targets updated`) in one status update, then — and only then — the VRouterConfig is created/updated. The reconcile returns a requeue without touching any other target.
2. A target whose spec already matches and which is not the current frontier is skipped (it either never needed an update or completed earlier in the walk) — the walk advances.
3. A target whose spec matches **and** is the current frontier (`status.rollout.lastUpdatedTarget`) is the one the mode-specific wait applies to: the walk requeues until the wait has elapsed (poll/soak for WaitForApplied, `waitInterval` measured from `status.rollout.lastUpdateTime` for FixedInterval), then advances past it.
4. If the walk reaches the end with no mismatch and the frontier's wait has elapsed, the rollout is finished for this render: `status.rollout` is left in place (a stale frontier is harmless — its wait has already elapsed) rather than cleared.

A target whose VRouterConfig exists and is not controlled by the binding (see "Configs that the binding does not control" above) stops the walk before any of the steps above, even when its spec matches the render: no stamp, no write, `Ready=False`, reason=`ConfigNotControlled`, no requeue. The frontier therefore never moves past that target; the targets before it are written as usual. If another object creates or takes over the config between the walk's read and its write (also a create that fails with AlreadyExists), the write is refused after the stamp. The stamp stays first, so that a crash between stamp and write never shortens the wait; for the refused write the walk puts the previous frontier back in the same status update that sets `Ready`. If that update fails, the stamp on the refused target is harmless: the walk stamped it only after the wait of the previous frontier had passed, and when the target is written later, the walk stamps it again at that write. The `Failed` halt of WaitForApplied ignores such a config. A config that the binding takes over and whose spec already matches gets only its owner reference written, with no stamp and no wait.

**Write-ahead stamping** is what makes the walk resumable and crash-safe: the stamp and the config write are two separate API calls (one status update, one spec write) that cannot be made atomic, so the stamp always goes out first. If the process crashes between them, the config spec is still mismatched on the next reconcile, so the walk re-detects the same first mismatch, re-stamps (refreshing the interval's start time), and retries — there is never a state where a config was updated but unrecorded, and the guaranteed gap between writes never shrinks.

**A stale frontier cannot advance the walk.** The walk decides from the binding in the informer cache. Right after a stamp and a config write, the cache can already show the written config but still the binding from before the stamp, with the old frontier (or none). From that copy the walk would pass the written config and write the next target in the same interval. The stamp is an `Update` with the `resourceVersion` of that copy, so it is rejected with a conflict, and the walk returns before it writes any config. The next reconcile reads a newer copy with the current frontier and waits for it. No uncached read is needed: the `resourceVersion` check also covers a stamp that another reconcile writes between the read and the write. The rule "at most one config written per wait" therefore holds on stale reads too; a config can only be written right after a stamp that the API server accepted for the current frontier.

**Universal write gate**: the same wait that gates advancing past the frontier also gates the **first write of every render**, not just the walk's own in-progress advance — a re-render arriving mid-rollout must not let its first write overlap with the still-in-flight previous frontier's commit (exactly the invariant rollout exists to enforce), and in FixedInterval mode skipping the gate could undershoot `waitInterval` between two consecutive writes. Concretely, before writing any first-mismatch target that is **not** the current frontier, the same wait computed for the frontier is applied. Two special cases:
   - **First mismatch IS the frontier itself** (the render changed while that target was still being waited on) → written immediately, no wait — single-router commits are already serialized by the VRouterConfig controller's `execPID` handling (§7.2).
   - **No frontier recorded** (`status.rollout` empty — first rollout ever) → gate passes immediately.

**Frontier evicted from `targetRefs`**: if the recorded frontier target is no longer in `spec.targetRefs` (removed mid-rollout), the gate **degrades to a pure time gate**: wait until `lastUpdateTime + waitAfterApplied` (WaitForApplied) / `+ waitInterval` (FixedInterval), then pass — never health-gate a target the user just evicted, since it is often removed precisely because it is dead, and waiting on its `Applied` would deadlock on a corpse. The time gate is still enforced so an overlapping commit isn't created; it depends only on `status.rollout`, not on the (possibly already orphan-deleted) VRouterConfig object itself.

**Frontier config missing or not controlled**: the same time gate applies when the frontier target is still in `targetRefs` but its VRouterConfig is missing or another object controls it, and the first mismatch is an earlier target. No write of the binding is in flight on that config, and its `Applied` condition says nothing about one. Waiting for that condition would wait for ever: the walk stops at the earlier first mismatch and never writes the frontier again. A frontier config that exists and that the binding controls still gates the walk on its `Applied` condition.

**Re-render mid-rollout needs no explicit restart**: because every reconcile re-renders and walks from the top, a spec change during a rollout implicitly restarts it — the first target whose config differs from the *new* desired spec becomes the new frontier (which may be the very first target again, for a change affecting everyone), while targets already matching the new render are left untouched. Combined with the universal write gate above, this preserves the stagger guarantee across the transition between the old and new render.

**Error handling and halt (WaitForApplied only)**: if **any** generated VRouterConfig belonging to the binding is `Failed` for its current generation (phase `Failed` and the `Applied` condition's `observedGeneration` equal to the config's `metadata.generation`) — checked across every desired target, not only the current frontier, so a target that completed earlier and later flips to `Failed` (e.g. a reboot-forced re-apply gone wrong) halts the rollout the moment the walk sees it — the walk **halts**:

- No further targets are written; all remaining targets keep their previous, known-working config.
- The reconcile requeues at `pollInterval` purely to **observe** recovery — it never re-dispatches the failed apply itself (config-level `Failed` has no auto-retry, per §7.2's "Key semantics", with the one target-conflict exception stated there).
- `Ready` is set to `False`, reason=`RolloutHalted`, message names the failed VRouterConfig (e.g. `VRouterConfig "mybinding.site-a-routers" is Failed`).

A `Failed` phase of an older generation does not halt the walk. Right after the walk rewrites the spec of a Failed config (the resume path below), the phase stays the `Failed` of the previous generation until the VRouterConfig controller dispatches the new one; the walk then waits for `Applied` like for any frontier, and `Ready` stays `False`, reason=`RolloutInProgress`. `Applied` counts the same way: only for the config's current generation.

A generated VRouterConfig whose spec matches the render and that is in conflict with an older VRouterConfig of the same target (§7.2 "One VRouterConfig per target") halts the walk in the same way, because it is never applied. The message then names the config, the target and the active config, e.g. `VRouterConfig "mybinding.site-a-routers" is not applied: VRouterTarget default/site-a-routers is used by the older VRouterConfig default/other.site-a-routers; only one VRouterConfig per target is applied`. The halt clears when the conflict ends (the other config is deleted or moves to another target, which queues the binding again) or when the target is removed from `targetRefs`.

A frontier VRouterConfig of the binding that is `Pending` because its target cannot be used — the `Applied` condition has reason `TargetNotFound` (the VRouterTarget does not exist) or `UnresolvedReference` (the target names a ProxmoxCluster of another namespace), for the config's current generation — does not halt the walk: a create of the target or a fix of the reference lets the config apply without a change of the binding, so the walk keeps waiting and polls at `pollInterval`. While it waits on such a config, in the frontier wait or in the write gate, `Ready` stays `False`, reason=`RolloutInProgress`, and the message names the config, the reason and the message of its condition, e.g. `waiting for VRouterConfig "mybinding.site-a-routers", which is not applied (TargetNotFound): VRouterTarget default/site-a-routers does not exist; the configuration is applied when it is created`. A frontier config that the binding does not control is not named: the write gate keeps only its time part for it. (A config whose `targetRef` itself names another namespace is never generated by a binding, whose targets are always of its own namespace.)

The halt is **not terminal**: it is re-evaluated fresh every reconcile, so it clears — and the very next reconcile proceeds normally — the moment either:
- the failed config recovers to `Applied` **for its current generation** (out-of-band fix, or a reboot-forced re-apply that succeeds this time), or
- a new render **changes the failed config's own spec** — this makes it a first-mismatch target again, and since it is also still the current frontier, the universal write gate's "first mismatch IS the frontier" rule lets it be overwritten immediately, with no wait.

Precisely **not** a resume path: a new render that changes only *other* targets' specs. The halting config's own desired spec is unchanged, so the halt check still finds it `Failed` with a matching spec and keeps the entire walk halted — no target is written, not even the other target whose spec did change. To make progress, fix the failed target itself, or remove it from `targetRefs`.

**Stuck-but-not-Failed** targets (e.g. VM stopped, so the apply is skipped and the config stays `Pending` forever) block the rollout indefinitely via the normal frontier wait (never `Failed`, so the any-Failed halt never triggers; never `Applied`, so the frontier wait never elapses) — deliberately, since proceeding past an unverified target defeats the mode's purpose. An in-flight apply that never completes is already bounded by the VRouterConfig-level apply timeout (§7.2), which eventually flips it to `Failed` and triggers the halt above instead.

**`Ready` as a fleet-level completion gate (WaitForApplied only)**: for this mode, `Ready` changes meaning from "configs were written" to "the rollout completed":

| Rollout state | Ready |
|---|---|
| in progress (from the first write until completion) | `False`, reason=`RolloutInProgress`, message reports progress (e.g. `2/5 targets updated`, or `waiting for all configs Applied` during the final completion check), or, in mode WaitForApplied, names the frontier config and its reason while that config waits for a target that cannot be used (`TargetNotFound`, `UnresolvedReference`) |
| halted on a Failed config, or on a config in target conflict | `False`, reason=`RolloutHalted`, message names the failed or conflicting VRouterConfig |
| completed: every generated config `Applied` for its current generation | `True`, reason=`ReconcileSucceeded` |

```bash
kubectl wait --for=condition=Ready vrouterbinding/mybinding --timeout=10m
```

now means "every router in this binding has successfully applied the current config" — the explicit `RolloutInProgress` False state during the walk is what makes this sound: without it, a stale `True` left over from the previous render would let `kubectl wait` return immediately.

The completion check (walk finished with no mismatch and the frontier's wait elapsed) additionally verifies **every** desired target's generated config is `Applied` for its current generation before setting `Ready=True` — not just the frontier the walk just finished waiting on. This is a **final consistency check**, not the primary failure-detection path: the any-Failed halt above already covers the common case; this additionally catches e.g. a target that is `Pending` (never `Applied`, never `Failed`) even though the frontier itself is `Applied`.

This evaluation happens at reconcile time, not continuously — after completion, a router that breaks later only flips `Ready` back to `False` once something triggers another reconcile. There is no `Owns(&VRouterConfig{})` watch wired up today to make this near-real-time; the only VRouterConfig watch is the filtered one for target conflicts and for configs that the binding does not control (create, delete, retarget — not status changes; see the table at the top of this section).

**`FixedInterval` deliberately does not get this property**: because it ignores Applied/Failed by design, its `Ready=True` only means the staggered writes finished — it says nothing about whether any router actually applied its config successfully. A target conflict does not stop the `FixedInterval` walk (as a Failed config does not), but at the end of the walk `Ready` is `False`, reason=`TargetConflict`, instead of `True`. `mode: Disabled` keeps the pre-rollout `Ready` semantics unchanged (success = all configs written this reconcile).

**Condition (for `kubectl wait`):**

| Condition type | Status=True | Status=False |
|----------------|-------------|--------------|
| `Ready` (mode `Disabled`) | all VRouterConfigs reconciled successfully | any reconcile error, a reference the controller refuses (reason=`UnresolvedReference`), a VRouterConfig with a generated name that the binding does not control (reason=`ConfigNotControlled`), or a generated VRouterConfig in target conflict (reason=`TargetConflict`) |
| `Ready` (mode `FixedInterval`) | the staggered writes for the current render finished (no health check) | rollout in progress (reason=`RolloutInProgress`), a `waitInterval` that is not greater than 0s (reason=`RolloutHalted`, nothing written), a generated VRouterConfig in target conflict at the end of the walk (reason=`TargetConflict`), a VRouterConfig with a generated name that the binding does not control (reason=`ConfigNotControlled`), a reference the controller refuses (reason=`UnresolvedReference`), or a render/orphan-cleanup error (reason=`ReconcileError`) |
| `Ready` (mode `WaitForApplied`) | every generated VRouterConfig is `Applied` for its current generation | rollout in progress (reason=`RolloutInProgress`), halted on a Failed config or a config in target conflict (reason=`RolloutHalted`), a VRouterConfig with a generated name that the binding does not control (reason=`ConfigNotControlled`), a reference the controller refuses (reason=`UnresolvedReference`), or a render/orphan-cleanup error (reason=`ReconcileError`) |

> `ReconcileError` is only set for a `renderAll`/`cleanupOrphans` failure, both of which happen before the mode dispatch; a reference that names another namespace or a missing object is reported as `UnresolvedReference` instead, and returns no error. An error from *inside* the rollout walk itself (e.g. a failed get/write of a generated VRouterConfig) is returned as a plain reconcile error — triggering controller-runtime's default requeue-with-backoff — without touching the `Ready` condition, which is left at whatever it was last set to (typically `RolloutInProgress` or `RolloutHalted` from a previous successful reconcile). A write that the binding refuses because it does not control the VRouterConfig is not such an error: the walk reports it as `ConfigNotControlled`.

```bash
kubectl wait --for=condition=Ready vrouterbinding/mybinding --timeout=60s
```

```go
// Orphan cleanup in BindingController.Reconcile()
desired := map[string]bool{}
for _, targetRef := range binding.Spec.TargetRefs {
    cfgName := fmt.Sprintf("%s.%s", binding.Name, targetRef.Name)
    desired[cfgName] = true
}

var existing v1.VRouterConfigList
client.List(ctx, &existing, client.InNamespace(binding.Namespace), client.MatchingLabels{
    "vrouter.kojuro.date/binding": binding.Name,
})

for _, cfg := range existing.Items {
    // The label narrows the list; only the controller UID proves the owner.
    if !desired[cfg.Name] && metav1.IsControlledBy(&cfg, binding) {
        client.Delete(ctx, &cfg)
    }
}
```

### 7.2 VRouterController

| Item | Description |
|------|-------------|
| Watch | VRouterConfig; also VRouterConfig create, delete, start of deletion and `spec.targetRef` change, mapped to the other VRouterConfigs of the same target (see "One VRouterConfig per target"); VRouterTarget, every event, mapped to the VRouterConfigs of its namespace whose `spec.targetRef` resolves to it (a config that names a target of the same name in another namespace is not queued) |
| Dependency | Provider-specific (KubeVirt: VMI + virt-launcher pod, local or in the remote cluster of `kubevirt.kubeconfig`; Proxmox: API endpoint) |
| Apply | Pre-check → dispatch `ExecScript(config, commands, save)` (provider renders/writes/executes internally) → poll |
| Status | `phase` is display-only; `observedGeneration` + `execPID` drive control flow |

**Stale reads and writes:** each reconcile reads the VRouterConfig from the informer cache, which can lag behind the status write of the previous reconcile: an event that arrives while `ExecScript` runs queues the config again, and that reconcile can start before the cache has the dispatch's status write. Every write of this controller (status, finalizer) is an `Update` that carries the `resourceVersion` of the copy read in this reconcile, so the API server rejects a write decided from a stale copy, or from a copy that another writer (for example the VRouterBinding controller updating the spec) changed since, with a conflict. A rejected decision is dropped. The controller logs one info line for it (object, the rejected write, the generation) and returns the conflict error (one exception, a dispatch record refused by a newer copy that already records a dispatch, follows below), so the manager queues the config again with its rate limiter, and the next reconcile decides again from a newer copy.

Three writes record a fact that cannot be observed again: the record of a dispatch (its pid), the record of an exec result, and the reset to Pending after a busy result (the provider releases a result once it is read, busy or not). On a conflict these are written again on a newer copy read from the cache, with a backoff of about one second in total (10 ms, doubling, 7 steps); a copy with the rejected `resourceVersion` comes from a cache that has not caught up and is skipped. The result and the busy reset are written only while the newer copy still shows the same `execPID`. The dispatch is written only while the newer copy shows no pid and the same status as the copy read in this reconcile, apart from the reports that the reconcile removed on its copy; a different status means an earlier reconcile already recorded a dispatch (the stale-cache case), and the record is dropped. A record written after a retry logs one info line. When the newer copy refuses a dispatch record because it already shows an exec handle of the same generation, the conflict is not returned: the controller logs one info line (the write, the pid of this dispatch, the recorded pid, the generation) and requeues after `execPollInterval` (3s) to poll the recorded exec, because that is the normal end of a stale read. When the budget ends, or a newer copy refuses a fact for any other cause, the conflict is returned as above.

**The last dispatch is remembered.** Writes that the dispatch does not make can still queue a reconcile before the cache shows the record: a status write of the target (for example "VM running state changed" or "boot ID recorded") or the 500 ms kubeconfig recheck. So the controller keeps in memory, per config, the last dispatch whose record this process wrote: the generation and the `resourceVersion` of the copy the dispatch was decided on (also when the record was written on a newer copy of a later generation), the handle, and the time. A reconcile whose cached copy has that same `resourceVersion` and generation is the stale copy: it makes no provider call and no write, and polls again after `execPollInterval` (3s); the copy with the record queues a reconcile of its own. Any other copy ends the entry, so every dispatch of the same generation that a later write asks for on purpose (a lost or busy result, an unconfirmed apply, a released target conflict) is not held back; a reapply request, a reboot that the target records after the dispatch, the deletion of the config, and an age of 30 seconds also end it (the cache normally catches up within milliseconds; a cache that is 30 seconds behind has a broken watch, and then the record check below is the only guard). A dispatch whose record write fails leaves no entry. The memory is per process: a second process, such as a new leader, does not have it.

A stale copy can still lead to a second `ExecScript` for a generation that is already dispatched (in a second process, or after the memory ended). The second run does no harm: the apply script takes a non-blocking guest lock, so a run that starts while another apply runs on the router exits at once with the busy exit code (75) and loads nothing; a run that starts after the first one ended loads the same full configuration again, with the same result. The record of the second dispatch carries the stale `resourceVersion` and is rejected, so the status keeps the pid of the first run, with no error (see above); the pid of the second run is not stored. A second load gives the same router configuration when `commands` holds only configuration commands (`set`, `delete`), because `load` replaces the whole configuration first. Commands with side effects outside the configuration, for example an operational `run` command that generates a key or resets a session, run a second time too.

A fact record is still lost in these cases: the cache does not show a newer copy within the retry budget; a write fails with an error that is not a conflict (for example a timeout, 429 Too Many Requests or a 5xx answer), on the first write or on a retry; the read of a newer copy during the retries fails; or the operator stops between the dispatch (or the read of the result) and the record. A lost dispatch record leads to a new dispatch, which the guest lock serializes. A lost result record, or a lost busy reset, leaves a pid whose result is gone: every provider reports it as lost (§2.2 for KubeVirt and Proxmox), and the config is applied again, which counts as one lost result (step 4).

**Reconcile flow:**

```
Reconcile():
  read VRouterConfig from the informer cache (see above)
  any write conflict below → log it at info level, return the conflict error
  if DeletionTimestamp set → onDelete (remove finalizer)
  if finalizer missing    → add finalizer, requeue
  → onChange

onChange():
  0. If spec.targetRef names another namespace (§6.2) → phase=Pending,
     execPID cleared, ApplyDeferred removed, Applied=False
     (reason=UnresolvedReference, message names the reference), written
     only when the status changes; return nil without requeue and without
     any provider call. Such a config takes no part in the conflict rule
     below. A spec change queues it again.
     Target conflict (see "One VRouterConfig per target"): list the
     VRouterConfigs from the cache. If another config is the active one of
     this config's target → record the conflict (phase=Pending, execPID
     cleared, Applied=False reason=TargetConflict), ask the active config to
     apply again if this config has run on the router, return nil without
     requeue and without any provider call.
     Then, if execPID == 0 and a retry hold for this generation has not
     passed (see "Retry interval" below) → requeue(rest of the hold), no
     provider call and no write
  1. Fetch VRouterTarget
     → not found → phase=Pending, execPID and execStartedTime cleared,
       ApplyDeferred removed (an EndpointUnreachable report too: the outage
       no longer concerns this config), Applied=False (reason=TargetNotFound,
       message names the target), written only when the status changes;
       return nil without requeue and without error, so the manager logs no
       "Reconciler error" and does not back off. The create event of the
       target queues the config (VRouterTarget watch), and its Pending phase
       dispatches the apply
     → provider.proxmox.clusterRef of the target names another namespace →
       the same report with reason=UnresolvedReference and a message that
       names the target and the reference; return nil without requeue and
       without any provider call. A spec change of the target queues the
       config again
     Remove a TargetConflict, TargetNotFound or UnresolvedReference report
     left from an earlier reconcile (on the copy only; see "One status
     write per dispatch" below), create provider
     → provider.New refuses the target as invalid (types.ErrInvalidTarget,
       for example an in-cluster KubeVirt target whose kubevirt.namespace
       names another namespace) → the same report as for a clusterRef of
       another namespace (reason=UnresolvedReference, the message names the
       target and the error text), decided on the copy as read, so it is
       written only when it changes; return nil without requeue. A spec
       change of the target queues the config again. All configs of such a
       target are refused alike, so the conflict rule of the target does
       not change; only the active config gets this report, a younger one
       keeps its TargetConflict report
     → any other error → return it (retried with backoff)
  2. IsVMRunning()
     → false → skip (VM stopped). For a local KubeVirt target, a config
       whose phase is Applied is reset to phase=Pending with Applied=False
       (reason=VMNotRunning) in one write, and the VM start re-triggers this
       config through the VMI watch; the generation check then applies it
       again. Such a target records no reboot time, so without the reset the
       new apply would depend on a reconcile that catches the boot while
       CheckReady fails. A Failed config is not reset. Proxmox and remote
       KubeVirt targets are not reset: the reboot time of the start forces
       their one new apply (step 5). A remote KubeVirt VM
       (kubevirt.kubeconfig set) has no local VMI event, and the target's
       vmRunning may not change if the VM restarts between two target polls,
       so this path returns requeue(60s) for a remote KubeVirt target.
  3. CheckReady()
     → fail → if an exec is in flight (execPID > 0) and it has been running
       longer than the apply timeout (measured from execStartedTime, backfilled
       to "now" on first observation if a config left mid-apply by an older
       controller version has execPID > 0 but no recorded execStartedTime),
       the router being unreachable does not excuse the apply from its
       timeout: clear execPID, set phase=Failed, condition Applied=False
       (reason=ApplyTimeout), return nil (no retry) — the same outcome as
       step 4's own apply-timeout handling below, so a persistently failing
       CheckReady cannot keep the config in Applying forever just because
       step 4 is never reached. Otherwise: if phase was Applied, reset
       phase=Pending and set condition Applied=False (reason=RouterNotReady,
       message includes the CheckReady error) in the same status write, since
       a previously-Applied result can no longer be trusted once the router
       stops answering ready checks (commonly a mid-reboot window). If phase
       was not Applied, status is left untouched (nothing to invalidate).
       Either way, requeue(10s); this is not treated as a reconcile error.
     CheckReady runs under a 60s deadline (checkReadyTimeout: a ping and two
     short guest commands take a few seconds; their polls have no end of
     their own). A check that runs out of time takes this same path.

  Endpoint not reachable (steps 2, 3, 4 and 7): a provider call that
  returns an *endpoint.UnreachableError (§2.5) ends the reconcile with
  requeue(endpointRecheckInterval = 15s) and no error. The providers of
  this controller do not probe: a held endpoint fails their calls at once
  until a probe of a target poll gets an answer. It is no decision about the
  config: an exec in flight keeps execPID, phase Applying and
  execStartedTime, and its apply timeout is judged only on an answer; no
  retry hold and no unconfirmed count changes. A config that would
  dispatch (no exec in flight, and a new generation or an unhandled reboot)
  is reported once per outage: phase=Pending, ApplyDeferred=True and
  Applied=False, both reason EndpointUnreachable, message with the endpoint,
  the start of the outage and its cause. The next outcome that is not an
  *endpoint.UnreachableError removes the report, an error answer too (the
  error is then returned as before): of IsVMRunning when it ends the
  reconcile (an error or a stopped VM), else of CheckReady. So an endpoint
  that answers the VM status and not the guest agent keeps the report
  without a write per reconcile. After CheckReady the removal is made on
  the copy only (see "One status write per dispatch" below).

  One status write per dispatch: a reconcile that dispatches makes no
  status write of its own before ExecScript. The removal of a report of an
  earlier wait (TargetConflict, TargetNotFound, UnresolvedReference, and
  EndpointUnreachable after CheckReady) is part of the write that records
  the dispatch. A write before the dispatch would queue the config again,
  and that reconcile could read the copy without the dispatch record from
  the cache and dispatch a second time. A reconcile that does not
  dispatch (CheckReady fails, the script start fails, the provider cannot
  be built, nothing is due) writes the removal at its end in a write of its
  own ("remove a report of an earlier wait"), unless another write of the
  reconcile carried it or a write was rejected.

  4. if execPID > 0:
       GetExecStatus(execPID)
       → still running, within the apply timeout → requeue(3s)
       → still running, past the apply timeout → clear execPID, set phase=Failed,
         condition Applied=False (reason=ApplyTimeout), return nil (no retry)
       → exec result lost (ErrExecResultLost: the operator restarted and lost
         its in-memory exec handles, or the guest agent no longer knows the
         pid, for example after it restarted or a guest reboot) → clear
         execPID, set phase=Pending, hold the next dispatch of this
         generation for the retry interval (3s, see "Retry interval" below),
         requeue(3s), so a later reconcile re-dispatches a fresh exec. The
         controller counts these resets per config and dispatched generation,
         in memory, like the unconfirmed applies of the daemon: the third lost
         result of a generation sets phase=Failed, execPID cleared,
         Applied=False (reason=ResultLost, message with the count, a note that
         the router may have applied the configuration, and the last error),
         with no retry. A reset counts only when its status write succeeds,
         so a stale copy whose pid result was already recorded adds nothing.
         The count is removed when the config is Applied or Failed, when a
         new generation is dispatched (the count is kept per generation),
         when the config is deleted, refused or in target conflict, and
         when a poll finds a lastRebootTime later than the start of the last
         exec whose result was lost (also a reboot that the target records
         only after the next dispatch): a reboot explains one lost result, so
         reboots during applies do not end in Failed for a healthy router,
         while an apply that loses every result (an output above the exec
         output cap of a remote KubeVirt API server, an apply that restarts
         the guest agent) ends after three dispatches. An operator restart
         starts the count again
       → any other GetExecStatus error (not recognized as lost, e.g. a
         transient network error; the KubeVirt/Proxmox "unknown pid" answer
         of the guest agent is recognized as lost, §2.2), within the apply
         timeout → return the error (controller requeues with
         backoff), execPID untouched
       → any other GetExecStatus error, past the apply timeout → same
         ApplyTimeout handling as "still running, past the apply timeout"
         above: clear execPID, set phase=Failed, condition Applied=False
         (reason=ApplyTimeout), return nil (no retry), so an error that
         repeats cannot keep the config in Applying
       → exit code 75 from the KubeVirt or Proxmox provider (busy: another
         apply run held the guest lock, and this run loaded nothing) → clear
         execPID, set phase=Pending, condition Applied=False (reason=ApplyBusy),
         condition ApplyDeferred=True (its lastTransitionTime, also named in
         status.message, stays from the first busy dispatch on, so a hung apply
         run is visible), hold the next dispatch of this generation for the
         retry interval (3s, see "Retry interval" below), requeue(3s), so a
         reconcile after the interval dispatches the same generation again. The provider has released the busy result, so this
         reset is a fact record, retried on a conflict like the exec result. This is not a failure, and there is no bound on the
         retries. An exit code 75 from the vrouter-daemon provider, which runs
         no apply script, is an ordinary exit code. A recorded result removes
         ApplyDeferred.
       → vrouter-daemon only: the ApplyConfig call failed (§9.8 lists the
         mapping). A final rejection (ErrApplyRejected) → clear execPID, set
         phase=Failed, condition Applied=False (reason ApplyRejected, message
         with the gRPC code and the daemon's text), return nil (no retry; a
         WaitForApplied rollout halts on it). A failure of
         the daemon or its connection (ErrApplyUnavailable) → clear execPID,
         set phase=Pending, condition Applied=False and ApplyDeferred=True (both
         reason DaemonUnavailable; ApplyDeferred keeps the last error and, in its
         lastTransitionTime, since when, across the next dispatches), hold the
         next dispatch of this generation for the daemon retry interval (30s,
         see "Retry interval" below), requeue(30s), so the current generation
         is dispatched again after it. An
         unconfirmed outcome (ErrApplyUnconfirmed: the router may have applied
         the configuration) → the same reset with reason ApplyUnconfirmed, for
         at most 3 dispatches of one generation; the third → phase=Failed, condition Applied=False
         (reason ApplyUnconfirmed, message says that the router may have
         applied the configuration), no retry. All of these are fact records,
         retried on a conflict like the exec result.
       → normal exit with exitCode == 0 (no signal) and no failure marker in
         the apply output → clear execPID, set phase=Applied, condition
         Applied=True (stamped with the generation this exec was dispatched
         for), return nil
       → exitCode != 0, OR the script was killed by a signal (message
         "killed by signal N"), OR a failure marker (Set failed / Commit
         failed / Delete failed) is present in the apply output even with
         exitCode == 0 (a set-time validation failure still lets `commit` exit
         0, see §7.4) → clear execPID, set phase=Failed, condition
         Applied=False (reason ConfigFailed, stamped with the generation this
         exec was dispatched for), return nil
       → exitCode == 97 with a transfer marker on a line of stderr (the start
         command of a transfer in parts could not rebuild the script, or the
         rebuilt script did not match its sha256, §7.5; the script did not
         run) → as above, but reason TransferFailed; the message names the
         case and carries the stderr of the tool. exitCode 97 without a
         marker (a command of the configuration) stays ConfigFailed. No
         retry, as for any Failed config

  5. Check reboot: force re-apply only if target.status.lastRebootTime is newer
     than the last reboot this config has already dispatched an attempt for.
     A single reboot forces at most one re-apply attempt — even if that
     attempt fails — instead of re-dispatching on every reconcile.
     target.status.lastRebootTime is set by ProxmoxClusterController (§7.3)
     and, for a VM in a remote KubeVirt cluster, by VRouterTargetController
     (§7.6). Local KubeVirt and vrouter-daemon targets never set it.

  6. if generation == observedGeneration and phase is Applied/Failed and no
     reboot force-apply is pending (step 5):
       return nil  ← already done for this generation

  7. (new spec, or a reboot not yet handled)
     decide the target conflict of step 0 again on the cache, because
     CheckReady can take seconds; on a conflict stop as in step 0
     set condition Applied=False (reason=Applying) for the generation about
     to be dispatched, before the script starts running
     pid = ExecScript(cfg.Spec.Config, cfg.Spec.Commands, save)
       — the provider renders the internal script template (§7.4) from these
       raw values and writes + executes it via QGA; the controller does not
       render or write the script itself
       → ErrScriptTooLarge (the payload passes a size limit, §7.5;
         the provider returns it before any guest call) → set
         observedGeneration=generation, phase=Failed, condition Applied=False
         (reason=ConfigTooLarge, message names the size, the limit and the
         provider), return nil (no retry, as for any Failed config; a
         WaitForApplied rollout halts on it)
       → any other error → return the error (controller requeues with backoff)
     record dispatch time; set execPID=pid, observedGeneration=generation,
     "last reboot handled" = target.status.lastRebootTime, phase=Applying.
     For a Proxmox target and a remote KubeVirt target, "last reboot
     handled" is the later of target.status.lastRebootTime and the dispatch
     time: the dispatch runs in the boot that is current then, so it handles
     every boot that started before it (§7.3, §7.6). A boot recorded after
     the dispatch, or recorded again with a later boot time, forces no
     second apply
     return requeue(3s) (the poll interval of a running script)

onDelete():
  remove finalizer → unblock deletion
```

**Key semantics:**
- `generation == observedGeneration` → exec for this spec version has been dispatched (running or finished)
- `generation > observedGeneration` → new spec available, dispatch exec
- A target reboot newer than the last reboot this config has already attempted forces exactly one re-apply for the current generation, regardless of `observedGeneration`
- Failed phase has no auto-retry; the config only re-dispatches when the user updates spec (new generation) or a reboot of the target is detected. Reboot detection exists for Proxmox (§7.3) and for a VM in a remote KubeVirt cluster (§7.6). A local KubeVirt target has none: its stop resets only an `Applied` config to Pending (step 2), and so does a failed readiness check (step 3), so a `Failed` config stays Failed after a restart. One exception: when a younger VRouterConfig of the same target that ran on the router stops because of the one-config-per-target rule, it resets `observedGeneration` of the active config, and a `Failed` active config dispatches once more (see "One VRouterConfig per target"). A reboot-forced apply that fails does **not** get re-dispatched again for the same reboot — this closes the hot-loop that a permanently-failing render (e.g. a bad `set` command) combined with a stale reboot timestamp used to cause.
- A dispatched apply that never exits is bounded by a fixed apply timeout; once exceeded, the config is marked Failed instead of being polled forever. There is currently no CRD field to tune this timeout per config. The timeout bounds "GetExecStatus keeps succeeding but reports still running", "GetExecStatus keeps failing with a non-lost error" (it would otherwise retry the error indefinitely without ever reaching Applied, Failed, or a fresh dispatch), and — as of the CheckReady-failure fix above — "CheckReady itself keeps failing", so a router that goes unreachable while an exec is in flight cannot pin the config in Applying forever just because step 4 (which normally evaluates this timeout) is never reached.
- If the previously dispatched exec's result can no longer be retrieved, the controller does not treat this as a normal error to retry indefinitely — it clears the exec handle and re-dispatches a fresh `ExecScript` call, since retrying the same (now-meaningless) handle can never succeed.
- `Applied` is set to `False` the moment a new generation (or a reboot-forced re-apply) is dispatched — not only on failure — so `kubectl wait --for=condition=Applied` cannot return early against a stale `True` left over from a previous generation while a new apply is in flight. The condition's `observedGeneration` reflects the generation the exec was actually dispatched for, not necessarily the object's current `.metadata.generation` (which may have moved on while the script was still running).
- `Applied` is also flipped to `False` (reason=`RouterNotReady`) the moment step 3's `CheckReady` fails on a config that was previously `Applied` — otherwise a stale `True` would let `kubectl wait --for=condition=Applied` report success for the entire window the router is unreachable, even though the controller no longer trusts that result. If the config was not previously `Applied` (already `Pending`/`Applying`/`Failed`), a `CheckReady` failure leaves status untouched — there is no stale `True` to clear.

**Retry interval:** after a busy result, or a lost result, the next dispatch of the same generation comes no sooner than 3 seconds later; after a vrouter-daemon result that is unavailable or unconfirmed, no sooner than 30 seconds later. A `RequeueAfter` alone does not enforce this: every write to the config queues it again at once (the status write of the busy record is one), and so does every event of a watched object (a VRouterTarget status write, a VMI event, a Secret event). Without a check, such a reconcile dispatched again at once: on a real router about one busy dispatch every 0.65 s. So the controller keeps, per config, a "not before" time and the generation it holds, and checks it in `onChange` right after the target conflict check (a config in conflict makes no provider call in any case). A reconcile before that time, with no script in flight, returns a requeue for the rest of the interval and makes no provider call and no write.

- The hold is for the generation that the last dispatch sent; after `requestReapply` reset `observedGeneration` to 0, that is the current generation. A second hold of the same generation that ends sooner does not shorten the first: the 3-second hold after a lost result does not cut a 30-second daemon hold short.
- The time is kept in memory, not in the status: a reconcile that starts right after the write that set it sees it even when the cache does not show that write yet, and no CRD field is needed. An operator restart loses it, which costs at most one early dispatch per config.
- A new generation is not held: the spec change is dispatched at once. If the router is still busy, that dispatch sets a new hold for the new generation, so spec changes add at most one dispatch each.
- A config that is Applied or Failed, that is in a target conflict (another config of its target is the active one), whose target does not exist, or whose `targetRef` or target `clusterRef` names another namespace, is not held (it waits for a change of an object, not for a timer, and dispatches at once when that change comes), and its hold is removed. The hold is also removed when the config is being deleted or is gone, and when a reconcile finds that it has passed or is for an older generation. The requeue at the end of every wait finds that, so a hold does not outlive its wait also when the config leaves the retry in another way (router not ready, VM stopped, target deleted).
- A predicate that drops status-only update events was not used: the controller depends on update events of the config that are not generation changes (the finalizer write and the deletion timestamp, the status write of the dispatch record, which starts the first poll at once, and a reset of `observedGeneration` by another writer to make the config apply again), and events of other objects would still start early reconciles.
- The other requeues of this controller have no such hold: the poll of a running script (3s) and the not-ready requeue (10s) write the status at most once per state change, so a write starts at most one early poll or readiness check, not a loop.

**Condition (for `kubectl wait`):**

| Condition type | Status=True | Status=False |
|----------------|-------------|--------------|
| `ApplyDeferred` | the dispatches cannot apply now and are repeated: another apply run holds the guest lock on the router (reason ApplyBusy), the vrouter-daemon or its connection is not available (reason DaemonUnavailable), or the outcome of the last vrouter-daemon apply is unconfirmed (reason ApplyUnconfirmed); the message holds the last error, lastTransitionTime is since when. Reason EndpointUnreachable: the Proxmox API, the remote API server or the vrouter-daemon address of the target does not answer (§2.5); the message names the endpoint, the start of the outage and its cause | (the condition is removed once a result is recorded, the config is marked Failed, or a target conflict is recorded; the EndpointUnreachable report is removed when the provider answers again, with any answer, an error too) |
| `Applied` | phase=Applied (for the generation the exec was dispatched for) | phase=Failed (reasons ConfigFailed, ApplyTimeout, ConfigTooLarge, TransferFailed, ApplyRejected, ApplyUnconfirmed, ResultLost), phase=Pending for a repeated dispatch (reasons ApplyBusy, DaemonUnavailable, ApplyUnconfirmed), phase=Pending while the endpoint of the target does not answer (reason EndpointUnreachable), an apply for a new generation/reboot has just been dispatched (phase=Applying), CheckReady failed on a config that was previously Applied (phase resets to Pending, reason=RouterNotReady), the VM of a local KubeVirt target stopped while the config was Applied (phase resets to Pending, reason=VMNotRunning), a younger VRouterConfig of the target ran on the router and this active config must apply again (phase=Pending, reason=ReapplyRequested, set with the reset of `observedGeneration` when no script is in flight), an older VRouterConfig uses the same target (phase=Pending, reason=TargetConflict), the VRouterTarget does not exist (phase=Pending, reason=TargetNotFound, removed when the target exists again), or `spec.targetRef` or the `clusterRef` of the target names another namespace (phase=Pending, reason=UnresolvedReference, removed when the reference is fixed) |

#### One VRouterConfig per target

The apply loads a full configuration, so two VRouterConfigs on one router replace each other: the last apply wins, and a config never adds to another one. More than one VRouterConfig per VRouterTarget is therefore not supported. The controller applies one of them and reports the others.

**Rule.** The VRouterConfigs of a target are the VRouterConfigs of its namespace whose `spec.targetRef` (namespace defaulted to the config's own) names that VRouterTarget object; a config that is being deleted does not count, nor does a config of another namespace that names the target (it is not applied, step 0). The **active** config is the first in the order: older `creationTimestamp` first, then namespace, then name. Only the active config is dispatched. Every other config of the target is **in conflict**: the controller makes no provider call for it — no `IsVMRunning`, no `CheckReady`, no file write, no exec. The rule is per VRouterTarget object; two VRouterTargets that point at the same VM are not detected.

**Status of a config in conflict.** `phase=Pending` (the `Failed` phase is not used: it has no automatic retry, and a conflict must end without user action), `execPID` and `execStartedTime` cleared, `status.message` and the `Applied` condition:

```yaml
status:
  phase: Pending
  message: 'VRouterTarget default/r1 is used by the older VRouterConfig default/a.r1; only one VRouterConfig per target is applied'
  conditions:
  - type: Applied
    status: "False"
    reason: TargetConflict
    message: 'VRouterTarget default/r1 is used by the older VRouterConfig default/a.r1; only one VRouterConfig per target is applied'
```

`kubectl get vrc` shows the reason in the `Reason` column (the reason of the `Applied` condition):

```
NAME   PHASE     REASON           TARGET   AGE
a.r1   Applied   ConfigApplied    r1       5m
b.r1   Pending   TargetConflict   r1       1m
```

The owning VRouterBinding reports the conflict in its `Ready` condition (§7.1).

**Recovery.** A create, a delete, the start of a deletion, and a `spec.targetRef` change of a VRouterConfig queue the other VRouterConfigs of the same target (for a retarget: of the old and of the new target), and the VRouterBindings that own them. When the active config is deleted, or moves to another target, or its binding stops listing the target, the next config in the order becomes active: its `TargetConflict` report is removed, and since its phase is `Pending` the generation check dispatches its apply. No action on the waiting config is needed.

**Decision from the cache only.** The decision reads the informer cache, at the start of each reconcile and again just before `ExecScript`. One informer delivers the events of one kind in order, so when a config is reconciled, the cache already holds every config whose create event came before its own; a config created in an earlier second is always seen. After a manager restart the cache is synced in full before the first reconcile. The remaining windows, and how each converges:

- **Same-second creation.** `creationTimestamp` has a resolution of one second. Two configs created in the same second are ordered by namespace and name, which can pick the config whose create event came later. The other config can then dispatch before it sees the active one.
- **Retarget.** An older config whose `spec.targetRef` is changed onto a target becomes the active config there at once, while a younger config may have applied or still be applying there.
- **API server clock skew.** With several API servers whose clocks differ, `creationTimestamp` can disagree with the event order across seconds too; the effect is as for the same-second case.

In each case the config that lost learns it on its next reconcile (the create or retarget event of the active config queues it). It then records the conflict, drops its exec handle, removes a `ApplyDeferred` condition, and makes no further call to the router. A busy retry in progress (phase `Pending`, reason `ApplyBusy`, requeue after 3 s) ends the same way: the conflict check runs before any provider call, so the requeued reconcile records the conflict and does not dispatch. If its status shows that it has run on the router, it also resets `status.observedGeneration` of the active config to 0. "Has run on the router" means an exec in flight, phase `Applying` or `Applied`, phase `Failed` with any reason except `ConfigTooLarge`, or phase `Pending` with reason `ReapplyRequested` (an active config that was asked to apply again; it ran before). A `Failed` run can still have changed the router: reason `ConfigFailed` can follow a commit that exited 0 (the failure marker is checked after it), and reason `ApplyTimeout` leaves a script that may still run in the guest. Only `ConfigTooLarge` is set before any script reaches the guest. `TransferFailed` counts as a run: the start command ran in the guest, and the rule does not depend on what it reports. The active config then applies again, after any script it has in flight has finished, so the router ends with the active configuration. It applies at most once per younger config that ran: each one resets `observedGeneration`, and the active config can dispatch between two resets. The extra apply loads the same full configuration and gives the same result. This is also true when the active config is `Failed`: the reset makes it dispatch once more, which is the one exception to "Failed has no auto-retry". The script of the config that lost may still run in the guest when the active config dispatches; the guest lock of the apply script (KubeVirt and Proxmox; the vrouter-daemon provider runs no apply script and has no such lock) keeps the two runs from overlapping: the run of the active config exits busy, the active config dispatches again every 3 s, and its run loads after the run of the config that lost has ended. The same holds when the active config is deleted while its script runs and the next config dispatches.

The same write sets phase `Pending` and `Applied=False` with reason `ReapplyRequested` on the active config when it has no script in flight, so `kubectl wait --for=condition=Applied` and a `WaitForApplied` rollout do not pass on a result that the router may no longer hold; a script in flight keeps its `Applying` report until its result is recorded. A success of that script is recorded as phase `Pending` with `Applied=False`, reason `ReapplyRequested`, for the current generation (not `Applied=True` with `observedGeneration` 0, which `kubectl wait` would pass), and a failure as `Failed`; either way the next reconcile dispatches again. The reset of the active config's `observedGeneration` is a decision from the cached copy of the active config, not a fact record, so a write conflict is logged and returned and not retried on a newer copy. The config that lost writes its own conflict report only after this reset succeeded, so its next reconcile still sees that it ran on the router and asks again on a newer copy, until the reset is written. The reset is written also when the cached copy of the active config already shows `observedGeneration` 0: that copy can be stale (the zero can belong to a dispatch that was recorded after it), and only the resourceVersion check of the write shows that the copy is current. A status that does not change is not stored again by the API server, so this write costs one request and no event. A fact record of the active config that lands in between keeps the reset (an exec result does not touch `observedGeneration`) or is dropped because the status changed (a dispatch record), and the next reconcile of the active config dispatches again.

**Upgrade from a version without this rule.** A cluster can already have two or more VRouterConfigs for one target. After the upgrade, the oldest one stays active and keeps its status; every other one shows `Pending`, reason=`TargetConflict`, and is not applied again. The router may hold the configuration of a younger config if that one applied last. So when a younger config was `Applied`, `Applying`, or `Failed` after a run in the guest before the upgrade, the active config applies again, at most once per younger config that ran (see above), and the router ends with the active configuration. A younger config that never reached the guest (phase `Pending`, or `Failed` with reason `ConfigTooLarge`) causes no extra apply.

```bash
kubectl wait --for=condition=Applied vrouterconfig/myconfig --timeout=60s
```

### 7.3 ProxmoxClusterController

| Item | Description |
|------|-------------|
| Watch | ProxmoxCluster (primary), VRouterTarget (informer for mapping; a target whose `clusterRef` names another namespace maps to no cluster) |
| Output | Updates `VRouterTarget.status.proxmoxNode` and `VRouterTarget.status.lastRebootTime`; `VRouterTarget.status.vmRunning=false` when Proxmox is unreachable |
| Requeue | `RequeueAfter(spec.syncInterval)` after a poll, successful or not; `RequeueAfter(remaining)` before the interval has passed |

**Reconcile flow (onChange):**

```
1. Check if syncInterval has elapsed since the later of lastSyncTime and
   lastAttemptTime; if not, requeue(remaining). A time more than one
   interval in the future (a clock set back) does not hold the poll back.

2. Read credentials from Secret (api-token-id + api-token-secret)
   → Secret not readable: Synced=False, reason=CredentialsNotFound; a key
     missing or empty: Synced=False, reason=InvalidCredentials. Written
     only when the condition changes; return the error; no poll
   Select the shared HTTP client for insecureSkipTLSVerify (see §2.4)

2b. Record the attempt: status.lastAttemptTime = now, written before the
   poll (write "record sync attempt"). A conflict ends the reconcile with
   no poll.

3. GET /api2/json/cluster/resources?type=vm  (tries endpoints in order)
   → Build map: vmid → {node, uptime}
   → failure: Synced=False, reason=FetchFailed (write "record failed
     sync"), then vmRunning=false on every running target of the cluster
     (write "mark VM stopped after a failed sync"); requeue(syncInterval)
   → every endpoint without an answer (§2.5): the same, with
     reason=EndpointUnreachable and a message that names the endpoint, the
     start of the outage and its cause, not the last error, so it changes
     once per outage
   → every endpoint held, so the sync sent no request: Synced=False with
     reason=EndpointUnreachable as above, and the targets keep vmRunning:
     a skipped sync learned nothing about the VMs. A sync in the outage
     writes only its attempt time
   → an endpoint answers again with an error: reason=FetchFailed replaces
     EndpointUnreachable

4. List the VRouterTargets of the cluster's namespace referencing this ProxmoxCluster (clusterRef.name == cluster.Name; a target of another namespace is never synced)
   For each target:
     a. Update status.proxmoxNode = map[vmid].node (or "" if not found)
     b. Detect reboot from Proxmox uptime: if 0 < uptime ≤ 1.5 × syncInterval →
        derive bootTime = (time uptime was observed) - uptime, and set
        lastRebootTime = bootTime only if that is more than a small tolerance
        (5s, absorbs uptime rounding and measurement skew) newer than the
        currently stored lastRebootTime
     c. If checkGuestUptime enabled:
          Async exec `cat /proc/uptime` via QGA, under a 10s context
          deadline (guestUptimeTimeout) for the exec and its polls
          If 0 < guest uptime ≤ 1.5 × syncInterval → derive bootTime and update
          lastRebootTime using the same rule as 4b (using the time the guest
          uptime value was actually read back, not the time the sync started,
          since the QGA poll can itself take up to the full 10s timeout)
     d. If the status changes: write VRouterTarget.status
        (write "record Proxmox node and reboot time")

5. Set status.lastSyncTime = now, Synced=True, reason=SyncSucceeded
   (write "record sync result")
   Return RequeueAfter(syncInterval); after any failed write, return the
   errors instead (the next reconcile waits in step 1)
```

**One poll per sync interval.** Every status write of a sync queues the cluster again at once: the cluster writes through the `For` watch, the target writes through the VRouterTarget watch. These reconciles must not poll Proxmox again. Step 1 checks a time in the status, not the requeue: `lastAttemptTime` is written in step 2b, before the poll, so every later write of the sync, on the cluster or on a target, comes after it, and the reconcile it queues finds the attempt and waits. A failed poll counts as an attempt, so an unreachable Proxmox is polled once per `syncInterval`, even when the error text differs on every call (each `Synced=False` write with a new message is a real change and queues a reconcile). `lastSyncTime` keeps its meaning, the last successful poll; a new field was needed because no existing field records a failed attempt (`lastTransitionTime` of `Synced` changes only when the status flips). The step 2b write carries the `resourceVersion` of the cluster copy read in this reconcile, so a reconcile that read a copy from before the last attempt (a lagging cache) gets a conflict there and does not poll. A spec change (for example a fixed endpoint) also waits for the rest of the interval.

**CRD upgrade.** Upgrade the CRDs with the operator. With an older ProxmoxCluster CRD the API server prunes `status.lastAttemptTime` on every write, so the wait falls back to `lastSyncTime` alone: a failed poll then sets no time, and an unreachable Proxmox is polled again by the reconciles that the own writes queue, as before this field existed. The `resourceVersion` check of the attempt write still keeps a reconcile on a stale cluster copy from polling.

**Writes and conflicts.** Every write is an `Update` that carries the `resourceVersion` of the copy read in this reconcile (finalizer: `add finalizer`, `remove finalizer`). A conflict logs one info line (kind, object, write); for a write that returns the conflict, controller-runtime also logs the returned error as "Reconciler error" (with a stack trace under the development logger that `cmd/main.go` sets). The VRouterTarget status has two writers: this controller and the VRouterTarget controller (`vmRunning`, §7.6; that controller does not return a conflict of its write and polls again after one second). A merge patch would write a value decided from an old copy over a newer one; with `Update`, each writer that decided from an old copy gets a conflict, and neither loses the field of the other. Per write:

- `record sync attempt`, `set Synced False <reason>` (credentials): decided again on the next reconcile; a conflict is returned, no poll is made.
- `record Proxmox node and reboot time`, `record sync result`, `record failed sync`: facts. The next poll is a full interval away, and a reboot is seen only while the uptime is low (at most 1.5 × `syncInterval`): a late or failed next sync loses it, and the VRouterConfig controller then does not apply the configuration again after the reboot. On a conflict these are written again on a newer copy, with the same budget as the fact records of the VRouterConfig controller (about one second, §7.2). The target result is written only while the newer copy is still the same VMID of this cluster; the reboot time goes through the same tolerance rule as 4b on the newer copy, so a reboot the copy already holds is not moved. The cluster result is written only while the newer copy shows the same `lastAttemptTime`.
- `mark VM stopped after a failed sync`: not a fact to keep. The newer copy can hold a newer `vmRunning` from the VRouterTarget controller, which asks the VM itself; the write is dropped, and the next sync decides again.

A conflict on one target does not stop the other targets; the errors are returned together after the last target and the cluster result are written, and the requeued reconcile waits in step 1.

**Purpose of `proxmoxNode` and `lastRebootTime`:**
- `proxmoxNode`: The provider factory reads this to build the Proxmox provider with the correct node name, since Proxmox QGA commands are node-scoped. Step 4a clears it to `""` (rather than leaving the previous value) when the VMID is absent from `/cluster/resources` — e.g. the VM was destroyed. Leaving a stale node cached here would otherwise let the provider factory's cached-node fallback target the wrong host if the same VMID is later reused on a different node. When `proxmoxNode` is `""`, the Proxmox provider falls back to a live `/cluster/resources` lookup on the next operation; if that lookup still cannot find the VMID (VM genuinely gone, not just moved), `IsVMRunning` reports "not running" rather than surfacing an error, so VRouterTargetController and VRouterConfigController take the same clean stopped path as an ordinary 404 from `/status/current` instead of looping on a reconcile error.
- `lastRebootTime`: VRouterController (§7.2) compares this against the last reboot it has already dispatched a forced re-apply for, to force re-apply after a reboot at most once per reboot. Deriving it as `bootTime = observedAt - uptime` (rather than stamping the sync's wall-clock time directly) and only advancing it when the new bootTime is meaningfully newer than the stored one means repeated syncs during the same reboot's low-uptime window settle on one stable value instead of continuously advancing lastRebootTime — which would otherwise make VRouterController force a redundant re-apply on every sync until uptime crossed the threshold. The two uptimes of one hard restart do not give the same boot time: the Proxmox uptime counts from the start of the QEMU process, the guest uptime from the kernel start, which is later by the firmware and boot loader time, often more than the 5s tolerance. A sync before the guest agent answers records the QEMU start, and a later sync of the same boot moves `lastRebootTime` to the kernel start. That second value does not force a second apply: a dispatch for a Proxmox target stamps the later of `lastRebootTime` and the dispatch time (§7.2 step 7), and the dispatch can only run after the guest booted, since CheckReady needs the guest agent and the router service.

---

### 7.4 Internal Script Template

The `internal/provider/qga` package (shared by the KubeVirt and Proxmox providers) maintains a hardcoded script template. The `config` and `commands` fields from VRouterConfig are passed straight through the provider's `ExecScript(config, commands, save)` and injected into this template to produce a complete vbash script, which is then written to the router and executed. This rendering happens inside the provider, not the controller — see §2.2.

```bash
#!/bin/vbash
if [ "$(id -g -n)" != 'vyattacfg' ] ; then
    (umask 077 && : >> '/run/vrouter-apply.lock')
    flock -n -o -E 75 '/run/vrouter-apply.lock' sg vyattacfg -c "/bin/vbash $(readlink -f $0) $@"
    rc=$?
    if [ -e "$0" ] ; then
        rm -f -- "$0"
    elif [ $rc -eq 75 ] ; then
        rc=1
    fi
    exit $rc
fi
rm -f -- "$0"
find '/root' '/tmp' -maxdepth 1 -type f \( -path '/root/vrouter-apply-*.sh' -o -path '/tmp/vrouter-apply.sh' \) -mmin +60 -delete 2>/dev/null
source /opt/vyatta/etc/functions/script-template
configure

# --- config section ---
{{- if .Config }}
load /dev/stdin <<'{{ .Delimiter }}'
{{ .Config }}
{{ .Delimiter }}
{{- else }}
load /opt/vyatta/etc/config.boot.default
{{- end }}

# --- commands section (optional) ---
{{- if .Commands }}
{{ .Commands }}
{{- end }}

commit
{{- if .Save }}
save
{{- end }}
```

- The leading `sg vyattacfg` re-run guard ensures the script runs in the group required to use the `configure`/`commit` config-mode commands even when the QGA `guest-exec` session that launched it does not already carry that group membership.
- `config`: loaded via `load /dev/stdin` as a config.boot fragment, terminated by a heredoc delimiter (`.Delimiter`)
- **Heredoc delimiter randomization**: `.Delimiter` is not a fixed string. `config` is built from lower-privileged user `params`, so a fixed delimiter (e.g. a literal `VYOS_CONFIG_EOF`) would let a config line equal to that marker close the heredoc early and run the remainder of the file as arbitrary shell, as root, inside the router VM. Each render generates an unpredictable random token (`VROUTER_CONFIG_EOF_<hex>`, `crypto/rand`-backed) and checks it against every line of `config`, growing the random suffix and retrying (up to a bounded number of attempts) on the astronomically unlikely chance of a collision. Rendering fails outright if a collision-free delimiter cannot be produced within that bound, rather than falling back to an unsafe fixed marker.
- `commands`: a single pre-joined block of `set` commands (already newline-joined by BindingController from one or more templates, or supplied directly on a hand-authored VRouterConfig) executed in configure mode — not a list iterated by the script template itself
- `commit` is always appended; `save` is conditional (default: true), controlled by `spec.save`
- **One script file per dispatch.** Each `ExecScript` call writes the script, compressed, to new part files `/root/vrouter-apply-<32 hex characters>.<NNNN>.part`, with the random part from `crypto/rand`; the start command rebuilds `/root/vrouter-apply-<32 hex characters>.sh` from them and starts that file (§7.5). Two dispatches, of one config or of two configs on one router, never write or run the same file, so a run cannot execute the script of another dispatch (issue #82). The name exists only inside the call; it is not stored in the status.
- **Directory `/root`.** `guest-file-open` (QEMU `qga/commands-posix.c`, `safe_open_or_create`; Proxmox `agent/file-write` calls it with mode `wb`) creates the file with `O_CREAT|O_EXCL` and then sets mode 0666 with `fchmod`, whatever the umask. The file itself is therefore readable and writable by every local user; only the directory keeps them out. In `/tmp` or `/run` any local user can list the directory, read the configuration (with its secrets) and change the script between the write and the start, and the script runs as root. `/root` is owned by root with mode 0700, so no other user can reach the file. If the path exists already, `guest-file-open` opens it without `O_CREAT` and follows a symlink; in `/root` no other user can create one.
- **Guest lock.** The first run (as root) starts the `sg` re-run under `flock -n -o -E 75 /run/vrouter-apply.lock` (util-linux `flock`). Two apply runs never overlap on one router, whichever configs dispatched them: a run that starts while another holds the lock gives up at once with exit code 75 (`types.ApplyBusyExitCode`, `EX_TEMPFAIL`), before it loads anything, and the controller dispatches again (§7.2 step 4). The lock is released when the re-run ends, also when it is killed, because only the `flock` process holds the lock descriptor; with `-o` (`--close`) the re-run and every process it starts do not inherit it, so a service that the commit starts and that outlives the apply does not keep the lock. If the `flock` process itself is killed while the re-run goes on, the lock is free early. The lock file is created mode 0600 (`umask 077`) in `/run`, a tmpfs that only root can write, so no other local user can open the file to hold the lock or replace it; it is not written through the guest agent, whose files are mode 0666. The re-run removes the script file when it starts, so after `flock` returns the first run tells the two meanings of 75 apart: a file that is still there means the re-run never started (busy), and the first run removes the file; a removed file means the re-run itself exited with 75 (an `exit 75` in `commands`), and the first run turns that into 1, so 75 from the script always means busy. The config commands stay at the top level of the re-run: the script framework defines `configure`, `load`, `commit` and `save` as aliases when it is sourced, and bash expands an alias only in a command it parses after that, so a subshell or a `{ }` group around them would fail with "Invalid command".
- **Self-removal.** After the `sg` re-run, the script removes its own file (`rm -f -- "$0"`). The outer run has already handed the path to the inner run, and the shell reads the script through the descriptor it opened, so the run continues; the configuration leaves the disk before `configure`, also if the run is killed later.
- **Stale files.** Part files stay when the writes succeed but the start never happens. When the start (or a write) fails, the provider removes the script file and every part file of the dispatch at once, best effort (`guest-exec /bin/rm`, or `agent/exec` on Proxmox). Each script run also removes, with `find`, apply script files and part files older than 60 minutes, and the file `/tmp/vrouter-apply.sh` that releases before per-dispatch names wrote. Every script has this sweep, the single Proxmox call too. The operator keeps no state for this. The removal after a failed transfer cannot catch every part: when the transfer bound or the caller's deadline ends a part write that is already on the wire, the server can still carry it out after the removal command, which is a separate request (on Proxmox, the API can run the two in either order). That part file then stays in `/root` (readable only by root; it holds a compressed piece of the configuration) until a script run that starts when the file is more than 60 minutes old removes it. A router that gets no further apply keeps the file until a person removes it.
- **Rare cases.** Two cases are known and not handled. (a) The guest clock steps forward by more than 60 minutes between the write of a script file and its run, while another apply run holds the lock: the stale-file sweep of the run that holds the lock removes the file of the waiting run, so when that run gives up busy, its file is already gone, and the first run turns 75 into 1. The result is a plain failure (phase Failed), not a busy retry; nothing is loaded twice. (b) The re-run cannot remove its own script file (its `rm` fails): an `exit 75` in `commands` then leaves the file in place, so the first run reads it as busy, and the controller dispatches the same generation again.
- **The guest exit code is not the sole success signal.** A `set` command that fails at set-time (e.g. an invalid interface address) prints an error to the output, but because the preceding `load` already left a committable diff, `commit` still exits 0 — so the exit code alone can mask the failure. The operator therefore also scans the combined apply output (stdout+stderr) for a curated list of router config validator failure markers (`Set failed`, `Commit failed`, `Delete failed`, matched case-insensitively) and reports `phase=Failed` on a match even when the exit code is 0. `set -e` in the apply script is not an option: the vyatta config-mode `set`/`load` functions return non-zero even on success, so it would abort valid configs.
- **A script that a signal ended is Failed.** The OOM killer, a signal, or a guest shutdown can end the script before it prints a failure marker. QGA then reports a `signal` and no exit code, and the controller reports `phase=Failed` with `killed by signal N` (see `ExecStatus` in §2.2).

### 7.5 QGA Script Execution Flow

KubeVirt and Proxmox both implement `ExecScript` as the same pattern internally — render the script (§7.4), transfer it, then start it — rather than exposing write and execute as separate interface calls; the caller only ever calls `ExecScript(config, commands, save)` followed by polling `GetExecStatus`.

**Transfer.** One guest agent call carries a bounded amount of data (one `virsh` argument on KubeVirt, one `agent/file-write` on Proxmox), so the provider sends the script in pieces (`qga.Transfer`):

Every script, for a transfer in parts and for the single Proxmox call alike, is rendered with `qga.RenderScript`. Its stale-file sweep (§7.4) names `-o -path '/root/vrouter-apply-*.part'`, which makes its fixed part 785 bytes (780 without `save`).

1. Check the size of the rendered script against `qga.MaxScriptBytes` (256 KiB) before any guest call.
2. Compress the script with gzip and compute the sha256 of the uncompressed script.
3. Write the compressed data to part files next to the script file: KubeVirt writes one part file in as many `guest-file-write` calls on one handle as it needs; Proxmox writes one part file per `agent/file-write`.
4. Start the fixed start program with one guest command: `/bin/sh -c <program> sh <script path> <sha256> <part paths in order>`. It joins the parts into one compressed file (`/root/vrouter-apply-<hex>.gz.part`), decompresses it into the script file and computes the sha256 of the script with `sha256sum < <script path>`, each step checked on its own (sh has no `pipefail`). It then removes the parts and runs `exec /bin/vbash <script path>` only when the computed sum is 64 characters long and equals the sent one; the length check keeps an empty or cut output of `sha256sum` from ever matching. Every other outcome removes every file of the transfer and exits 97 (`providertypes.TransferFailedExitCode`) with one of two fixed marker lines on stderr, after the message of the tool that failed:
   - `vrouter-apply-transfer: the apply script could not be rebuilt from the transferred parts; it did not run` (`TransferRebuildFailedMarker`): the join or `gzip` failed, or a tool is missing. Causes: a part that is lost or cut, data that is not gzip, a full disk, a directory that cannot be written.
   - `vrouter-apply-transfer: the apply script rebuilt from the transferred parts does not match the sha256 of the script the operator sent; it was removed and did not run` (`TransferMismatchMarker`): the script was rebuilt but has another sum, for example after a part of another dispatch or a changed part.

   A part out of order or written twice gives one of the two, depending on whether `gzip` rejects the data. Only the comparison of the sums gates the run. The controller reports either as phase Failed, reason `TransferFailed` (§7.2 step 4). `exec` keeps the process ID that the provider polls, so the exit status is the one of the apply script, and the busy code 75 still reaches the controller.

The check costs no extra guest call: it runs in the start command. The start program is a constant and holds no data from the configuration; the paths and the sum are its arguments. It needs `sh`, `cat`, `gzip`, `sha256sum` and `rm` in the guest (Debian essential packages `dash`, `coreutils` and `gzip`); it uses no option that busybox lacks (busybox `sha256sum -c` has no `--status`), and the unit tests run it with GNU coreutils and with busybox, and under `dash`, `bash` and the `sh` of busybox. CI installs the `busybox` package in the Test job, where a missing busybox fails the test instead of skipping it. A small script takes the same calls as before the transfer: KubeVirt open, one write, close and the start (4 pod execs); Proxmox one `agent/file-write` and `/bin/vbash` (2 requests, the unchanged single call below).

**KubeVirt** (WebSocket pod exec into virt-launcher pod, §2.3):

```go
// tr := qga.NewTransfer("KubeVirt", script): size check, gzip, sha256, new script path
// part := tr.PartPath(0), e.g. /root/vrouter-apply-<hex>.0000.part
openCmd := fmt.Sprintf(`{"execute":"guest-file-open","arguments":{"path":%q,"mode":"w"}}`, part)
for _, chunk := range tr.Chunks(writeChunk) { // in order, on one handle
    writeCmd := fmt.Sprintf(`{"execute":"guest-file-write","arguments":{"handle":%d,"buf-b64":"%s"}}`, handle, b64(chunk))
}
closeCmd := fmt.Sprintf(`{"execute":"guest-file-close","arguments":{"handle":%d}}`, handle)

// ExecScript: guest-exec of the start program → returns PID
execCmd := qga.GuestExec(tr.StartArgs([]string{part}), true)
// {"execute":"guest-exec","arguments":{"path":"/bin/sh","arg":["-c","<start program>","sh",
//   "/root/vrouter-apply-<hex>.sh","<sha256>","/root/vrouter-apply-<hex>.0000.part"],"capture-output":true}}
// → save PID to status.execPID, return RequeueAfter(3s)

// GetExecStatus: guest-exec-status (called on next reconcile)
statusCmd := fmt.Sprintf(`{"execute":"guest-exec-status","arguments":{"pid":%d}}`, pid)
// → check exited field, update phase accordingly
```

`writeChunk` depends on the path to the guest:

- **Local cluster:** 98238 bytes, the largest piece whose `guest-file-write` command (base64, fixed JSON, a handle of up to 20 characters) fits in one `virsh` argument, Linux `MAX_ARG_STRLEN` (32 × 4 KiB pages, including the NUL).
- **Remote cluster:** 4096 bytes (`kubevirt.RemoteWriteChunk`). The pod exec carries the command in the URL query, and a reverse proxy in front of a remote API server can limit the request line (nginx: 8 KiB by default). With 4096 bytes the request line stays below 7 KiB with the longest namespace (63), pod (253) and VM (63) names. The 7 KiB is computed by a unit test from the real exec URL; it was not observed through a real proxy.

When a write fails, or the guest agent reports fewer bytes written than the write carried (`count` of the `guest-file-write` reply), the provider closes the handle (best effort) so the guest agent does not keep it open, removes the part file and the script file, and starts nothing. The dispatch then fails as an exec error and the controller retries it.

**Proxmox VE** (REST API):

```
# Transfer: one request per part, in order; 46080 bytes of compressed script per part,
# sent base64 with encode=0 (exactly 61440 characters for a full part)
POST /api2/json/nodes/{node}/qemu/{vmid}/agent/file-write
  { "file": "/root/vrouter-apply-<hex>.0000.part", "content": "<base64 part>", "encode": 0 }

# ExecScript → returns PID
POST /api2/json/nodes/{node}/qemu/{vmid}/agent/exec
  { "command": ["/bin/sh", "-c", "<start program>", "sh", "/root/vrouter-apply-<hex>.sh", "<sha256>",
                "/root/vrouter-apply-<hex>.0000.part", "/root/vrouter-apply-<hex>.0001.part", ...] }

# GetExecStatus (called on next reconcile)
GET /api2/json/nodes/{node}/qemu/{vmid}/agent/exec-status?pid={pid}
```

**Two paths on Proxmox.** The transfer in parts (`encode: 0`, several part files, the start command) has not run against a real Proxmox VE host; no CI job has one. A script that one `agent/file-write` carries — at most 61440 characters of content and a JSON body of at most 64 KiB, the checks that fail as `ConfigTooLarge` without the transfer — therefore takes the single call of before: one `agent/file-write` with `{"file": "/root/vrouter-apply-<hex>.sh", "content": "<script>"}` (PVE base64-encodes it), then `agent/exec` of `["/bin/vbash", "/root/vrouter-apply-<hex>.sh"]`, and `rm -f` of that file when the start fails. A unit test compares these requests byte for byte with recorded requests: the request format is the one of the code before the transfer, and the script carries the sweep of part files. Only a larger script, up to `qga.MaxScriptBytes`, uses the parts below. KubeVirt has one path for every size: the e2e job runs it on the real router image.

`agent/file-write` always truncates (mode `wb`) and has no handle, so each part is its own file. A full part is exactly the 61440 characters of the `content` `maxLength` (qemu-server `Agent.pm`), and its JSON body stays below the 64 KiB POST limit of PVE API daemons before libpve-http-server-perl 5.2.1 whatever the data, because base64 needs no JSON escaping. When a part or the start fails, the provider removes every part written so far and the script file.

**Apply payload size limits.** The provider checks the size before any guest call and returns `providertypes.ErrScriptTooLarge` (a `*ScriptTooLargeError` with size, limit and unit); the controller then fails the config with reason `ConfigTooLarge` (§7.2 step 7). The rendered script is the config plus the commands plus a fixed part of 785 bytes (780 without `save`), plus one newline when commands are set. On Proxmox a script over the single-call checks (61440 characters, 64 KiB body; largest config 60655 characters) goes to the parts; it no longer fails.

| Provider | Check | Limit | Largest config (no commands, `save: true`) | Source |
|---|---|---|---|---|
| KubeVirt, Proxmox VE | rendered script bytes | 262144 bytes (256 KiB, `qga.MaxScriptBytes`) | 261359 bytes (about 255.2 KiB) | The router must commit the configuration within the apply timeout of 5 minutes (see below); the transfer itself is not the limit |
| vrouter-daemon | JSON config payload bytes | 4 MiB − 1 KiB | about 4 MiB after JSON escaping | default gRPC receive limit (4 MiB) of the vrouter-daemon server and agent; 1 KiB stays for the other message fields |

**Commit time.** The commit time of the router grows faster than the size of the configuration. Measured in CI on a DozenOS guest with 2 vCPUs (KVM on a GitHub runner), loading the default configuration plus one large section with `save`:

| Section | 50 KB | 200 KB | 500 KB | 1 MB |
|---|---|---|---|---|
| one firewall network group, `network 10.x.y.0/24` entries | 1.3 s | 160 s | 353 s | more than 720 s |
| one firewall rule set, rules with address, port and protocol | 2.5 s | 152 s | 303 s | more than 720 s |

A configuration of 500 KB passes the apply timeout of 5 minutes, so the limit is 256 KiB of script. A faster router commits more in the same time, a slower one less.

Other bounds apply to every provider: one VRouterConfig object must fit in the etcd request limit (1.5 MiB by default), and `kubectl apply` client-side apply stores the object in an annotation of at most 256 KiB, so a config close to that size needs `kubectl create`/`replace` or server-side apply. See [issue #70](https://github.com/tjjh89017/vrouter-operator/issues/70).

**Time of one dispatch.** `ExecScript` runs inside the reconcile, and each controller runs one reconcile worker, so every other router waits while a dispatch transfers its script. The number of guest calls follows from the compressed size; the worst case is a script that does not compress:

| Path | Calls for a 256 KiB script that does not compress | Calls for a 256 KiB router config (gzip 6× to 40×) |
|---|---|---|
| KubeVirt, local | open + 3 writes + close + start = 6 pod execs | open + 1 write + close + start = 4 pod execs |
| KubeVirt, remote | open + 65 writes + close + start = 68 pod execs | open + 2–11 writes + close + start |
| Proxmox VE | 6 `agent/file-write` + start = 7 requests | 1–2 `agent/file-write` + start |

One pod exec of a QGA command took about 0.15 s in CI (`kubectl exec` from the runner, process start included), so the worst case is about 1 s on a local cluster and about 10 s on a remote cluster with the same latency; each remote pod exec is bounded by 30 s. The whole transfer, from the first write to the start (and on Proxmox the node lookup), is bounded by `qga.TransferTimeout` (60 s); a transfer that passes it fails as an exec error, its files are removed, and the controller retries with backoff. The removal after a failed transfer runs with its own bound of 10 s (`qga.CleanupTimeout`) per removal call, also after the transfer bound has passed. So one dispatch holds the reconcile worker for at most about 80 s (60 s transfer, 10 s handle close, 10 s removal on KubeVirt). The transfer is not spread over several reconciles: a part written in one reconcile would have to be found again by the next one, which needs state in the status, and the worst case on a LAN is only about 10 s. The bound also keeps a transfer far below the 60 minutes after which the stale-file sweep of another run removes part files. The transfer time does not count against the apply timeout: `status.execStartedTime` is stamped after `ExecScript` returns.

### 7.6 VRouterTargetController

| Item | Description |
|------|-------------|
| Watch | VRouterTarget (primary; only a create or a `metadata.generation` change, so a status write, of this controller or of the ProxmoxCluster controller, does not start an extra poll); VirtualMachineInstance (local KubeVirt only, mapped by name+namespace; registered only when the local cluster serves the kind at startup, see "Clusters without KubeVirt" below); Secret metadata (mapped to the targets whose `kubevirt.kubeconfig.secretRef` names it) |
| Output | Updates `VRouterTarget.status.vmRunning`; for a running VM in a remote KubeVirt cluster also `status.bootID` and `status.lastRebootTime`; `status.conditions` Ready=False (reason `UnresolvedReference`) for a target that is not used |
| Requeue | `RequeueAfter(60s)` (poll interval) after a poll, also when the provider or the VM state check fails; `RequeueAfter(1s)` after a conflict of the status write; any other error of the status write is returned and retried by the rate limiter of the manager |
| Finalizer | None — this controller only reports status on an object other controllers reference; it does not own external resources to clean up |

**Delays of the watch filter.** A ProxmoxCluster that is created after its target is seen by the target poll after at most 60 seconds, because neither the cluster nor its status writes to the target start a poll. A migrated Proxmox VM is seen by the target poll on its new node after at most 60 seconds, because the new `proxmoxNode` that the ProxmoxCluster controller writes is a status write and starts no poll.

**Reconcile flow (onChange only; there is no delete-time branch):**

```
1. Get VRouterTarget; NotFound → return (nothing to do)

1b. provider.proxmox.clusterRef names another namespace (§6.2) → set
   status.conditions Ready=False, reason=UnresolvedReference, message names
   the reference (write "report a target that is not used", only when
   the condition changes); return nil without requeue and without a poll. A
   spec change starts the next reconcile. A target whose reference can be
   used loses such a Ready condition (write "remove reference report"); a
   used target has no Ready condition. A target that provider.New refuses
   as invalid (step 2) gets the same report with the error text as message
   (write "report a target that is not used"), and is not polled. A conflict of either write is not
   returned: it logs one info line and requeues after 1s, as the poll
   write does, because the ProxmoxCluster controller also writes the
   target status

2. Build provider via provider.New(ctx, target, client, provider.Options{...}) (§2.2, §9.6.1)
   (before the report of step 1b is decided, so a refusal and its removal
   are one write)
   → types.ErrInvalidTarget → the report of step 1b with the error text;
     return nil without requeue and without a poll
   → other error (e.g. referenced Secret/ProxmoxCluster not yet available) →
     log + requeue(60s); status.vmRunning is left at its last value

3. running, err := prov.IsVMRunning(ctx)
   → *endpoint.UnreachableError (§2.5) → debug log only,
     requeue(min(RetryAt - now, 60s)), no error; status.vmRunning is left
     at its last value, also for a poll that the gate skipped. This poll is
     the probe of the endpoint (provider.Options.EndpointProbes): the
     VRouterConfig controller does not probe
   → error → log + requeue(60s); status.vmRunning is left at its last value
   → success → each provider treats "VM not found" as a clean stopped
     result rather than an error: KubeVirt reports false when the
     VirtualMachineInstance is missing, and Proxmox reports false when the
     VMID is absent from the cluster (VM destroyed) or the node returns 404

4. if running != status.vmRunning: set status.vmRunning = running

5. if running and the target is a remote KubeVirt target (kubevirt.kubeconfig
   set): read the guest boot ID (see "Restart of a remote KubeVirt VM" below)
   → error → change nothing (log at debug level)
   → status.bootID empty → set status.bootID; also set
     status.lastRebootTime = bootTime when the earliest
     lastRebootHandledTime of the target's configs (any namespace, matched
     by the resolved spec.targetRef) is before bootTime and bootTime passes the stored
     lastRebootTime; a failed List of the configs changes nothing
   → same as status.bootID → change nothing
   → different → set status.bootID and
     status.lastRebootTime = max(bootTime, previous lastRebootTime + 1s),
     both in whole seconds

6. if step 4 or 5 changed the status: one Update of the status that
   carries the resourceVersion of the cached copy (write "record VM state
   and boot ID"). A conflict logs one info line and returns
   requeue(1s) with no error: the ProxmoxCluster controller also writes
   the status of a Proxmox target, so a conflict is a normal event and
   not a reconcile error. Any other write error is returned. The write
   is not retried on a newer copy: the next poll observes every value again (the
   guest keeps its boot ID for the whole boot, and the stored ID stays
   the old one), and takes the same decision. For the first boot ID the
   earliest dispatch is read again; it can only have moved past bootTime
   if a config dispatched in the current boot meanwhile, and that apply
   already covers the boot, so no re-apply is lost or doubled
     — VRouterConfigController watches VRouterTarget via configsForTarget,
       so this status write alone re-triggers reconciles of every
       VRouterConfig referencing this target; no explicit enqueue needed

7. return requeue(60s)
```

**VMI watch mapping** (`vmiToVRouterTargets`, KubeVirt only): on any VirtualMachineInstance event, lists all VRouterTargets and enqueues the ones whose `spec.provider.kubevirt.name` and resolved namespace (defaulting to the target's own namespace, the same rule the provider factory applies, §2.2) match the VMI's name and namespace. This makes a VM start/stop transition visible immediately instead of waiting up to 60s for the next poll. A target with `kubevirt.kubeconfig` set never matches: the VMI watch sees only the local cluster, and a local VMI with the same name and namespace is a different VM. Remote KubeVirt targets therefore rely on the 60s poll here, and VRouterConfigController requeues a config whose remote VM is not running (§7.2 step 2). VRouterConfigController's `vmiToVRouterConfigs` applies the same skip. Proxmox targets have no equivalent watch and rely solely on the 60s interval here; `status.proxmoxNode` and reboot detection for Proxmox are instead driven by ProxmoxClusterController's own poll (§7.3).

**Restart of a remote KubeVirt VM (experimental)**: no VMI event reaches the operator from a remote cluster, and a VM that restarts between two polls is running at both, so `vmRunning` does not change, and a config that is `Applied` is not reconciled again. With `save: false` the router then runs its saved configuration. Step 5 detects the restart by a guest boot ID instead:

- The read is one guest call: `guest-exec` of `/bin/cat /proc/sys/kernel/random/boot_id /proc/uptime` and its `guest-exec-status` (`qga.BootIDCommand`), bounded to 10s. The boot ID is a random UUID that the guest kernel makes at each boot. The boot time is the operator time after the read minus the uptime (the first field of `/proc/uptime`, `CLOCK_BOOTTIME`), so the guest clock is not used; the value lies at most the read's duration after the real boot.
- A changed ID sets `lastRebootTime`, and VRouterConfigController applies the active config of the target once (§7.2 step 5). A config that a target conflict blocks is not applied: the conflict check before each dispatch (§7.2 step 7) stops it, also for a reboot. A config that already applied in the new boot on its own — its `CheckReady` failed while the guest booted, which resets an `Applied` config to Pending — is not applied a second time, because its dispatch stamped the dispatch time (§7.2 step 7). The result is one apply per detected boot.
- Delay: up to one poll interval (60s) after the guest agent answers again, plus `CheckReady` and the apply. Several restarts between two polls count as one.
- No false reboot: a guest clock step changes neither the boot ID nor `CLOCK_BOOTTIME`; a live migration moves the running kernel to another pod, so the ID stays (a read during the handover fails and changes nothing); a restart of the guest agent does not restart the kernel; `status.bootID` survives a restart of the operator; a failed read (agent not up yet, a timeout, output that is not a UUID and an uptime) changes nothing and is not a reconcile error. A stopped VM is not read, and it keeps its recorded ID, so the next boot shows as a change.
- First observation: the first ID a target records (a new target, or the first poll after an upgrade from a version without `bootID`) sets `bootID`. It also sets `lastRebootTime` to the boot time when a config of the target was dispatched before that boot started. The dispatch stamp of a remote target is the dispatch time (§7.2 step 7), so such a config applied in an earlier boot whose end no poll saw: the guest restarted before the first successful read, for example while its agent was not up at the target's first polls. That config applies once again. In every other case the apply of the current generation covers the current boot, and an `Applied` config does not run again: a config dispatched in the current boot, a config not dispatched yet, or a config from an operator version without `bootID`, which stamped no dispatch time for a remote target. A restart between the last poll of the old operator version and the first poll of the new one is therefore not detected. The first ID never moves `lastRebootTime` back.
- A change of `kubevirt.name`, `kubevirt.namespace` or the kubeconfig to another VM reads another ID, and the active config applies once more.
- Not covered: a guest without `/bin/cat` or the boot ID file fails every read, so detection stays off for it (the guest images in use are Linux and have both).
- Cost: one guest call per poll of a running remote VM, which is two pod execs (`guest-exec`, `guest-exec-status`; more if `cat` has not exited at the first status call) and one virt-launcher pod List, next to the VMI Get of `IsVMRunning`. Before this change a poll made the VMI Get only. A first ID also lists the VRouterConfigs of the namespace from the informer cache.
- Scale (an estimate, not a measurement): a poll of a running remote target took one VMI Get before and now takes a VMI Get, a Pod List and two pod execs, about 0.3 to 1 second. A guest agent that does not answer costs up to 10 seconds (`bootIDReadTimeout`). VRouterTargetController has a single worker for every target, local, remote and Proxmox. With about 60 to 120 running remote targets, or about 6 guests that do not answer, one round of polls takes longer than 60 seconds. The poll period of every target then grows to the length of the round. Restart detection of remote targets is late by that time, and `vmRunning` of local and Proxmox targets is updated late. The queue does not grow, because it holds each target once. No code bound exists for this.
- CRDs: an operator of this version with an older VRouterTarget CRD loses `status.bootID` on every write, because the API server prunes the unknown field. `lastRebootTime` is in the older CRD and stays. Every poll is then a first observation and runs the first-ID rule: detection falls back to comparing the earliest dispatch stamp of the target's configs with the boot time computed on that poll. A restart after a dispatch still sets `lastRebootTime` and forces one apply. This is less exact than the boot ID: the computed boot time moves later when the VM is paused for a long time (the guest uptime does not count the pause), when the leader moves to a node whose clock is ahead, or when a read is slow. A move past a dispatch stamp causes one extra apply, which is a full load of the same configuration. The "guest boot ID recorded" line is logged at debug level only. A poll that changes no stored field sends a status update that changes nothing, so it causes no watch event. Upgrade the CRDs with the operator.
- Local KubeVirt targets make no boot ID read: the VMI watch re-runs the config reconcile when the VMI changes, and step 3 of §7.2 re-applies an `Applied` config after its router was not ready.

**Error handling and staleness**: a persistent `IsVMRunning` error (as distinct from a clean "not found") leaves `status.vmRunning` at its last observed value with no signal that the value may now be stale — there is no `lastProbeTime`/`Unknown` state today. `status.vmRunning` is display-only (a printer column, §9.2); no controller gates behavior on it, so this is a documented gap rather than a live bug. See the "VRouterTarget Health Probe" item in `docs/TODO.md` for the proposed fix and why it has not been implemented yet.

**Clusters without KubeVirt**: the operator starts on a cluster that does not serve the KubeVirt `VirtualMachineInstance` kind (for example, one that only manages remote KubeVirt, Proxmox or vrouter-daemon targets). At startup, `cmd/main.go` asks the manager's REST mapper whether `kubevirt.io/v1` `VirtualMachineInstance` is served (`controller.LocalKubeVirtServed`). Only a no-match answer means "absent"; any other error stops startup, so a transient API failure cannot silently turn the watch off. When the kind is absent, VRouterTargetController and VRouterConfigController register no VMI watch (`SkipVMIWatch`), and the operator logs one line saying that the local VMI watch is off and that a restart is needed after KubeVirt is installed. Without this check, a watch on an unserved kind never syncs and the manager exits after its cache-sync timeout. The check runs once at startup; there is no dynamic CRD watch. On such a cluster, a target without `kubevirt.kubeconfig` gets a fast no-match error from the VMI lookup, which is logged and retried like any other `IsVMRunning` error; it is not read as "VM stopped". Targets with `kubevirt.kubeconfig` are unaffected, because their clients use the remote cluster's own API discovery.

**Kubeconfig Secret watch** (`secretToVRouterTargets`): a metadata-only watch on Secrets enqueues the VRouterTargets in the Secret's namespace whose `kubevirt.kubeconfig.secretRef.name` names it, so a rotated kubeconfig takes effect without waiting for the next poll. VRouterConfigController has the same watch (`secretToVRouterConfigs`), mapped through those targets to their VRouterConfigs, so a config whose provider build failed on a bad kubeconfig retries at once instead of after its error backoff. The watch itself is metadata-only (it holds no Secret data). The kubeconfig read, however, goes through the manager client, whose cache holds full Secret objects cluster-wide once the first Secret is read through it; the Proxmox credential read already does the same. The two are fed by two informers, which can be apart: a reconcile queued by the metadata event can read the old Secret from the typed cache and build the clients from the old kubeconfig, and no later event corrects that (one CI run used the old endpoint for about 10s). So each controller records the `resourceVersion` of the last event of each kubeconfig Secret that a remote target references, and a reconcile of such a target (or of a config of it) that finds an older copy in the typed cache makes no provider call and reads it again after 500ms. The record is dropped once the copy matches, and is not waited for longer than 30s after the event.

**Relationship to the provider factory**: `provider.New` (§2.2) is called fresh on every reconcile rather than caching a provider instance across reconciles, so a change to `target.spec.provider` or the underlying Secret/ProxmoxCluster takes effect on the very next poll with no separate rebuild step. The remote KubeVirt clients are the one cached part; the cache rebuilds them when the kubeconfig Secret's `resourceVersion` changes (§9.6.1), so the same rule holds.

---

## 8. RBAC Requirements

```yaml
rules:
- apiGroups: [""]
  resources: ["pods/exec"]
  verbs: ["get", "create"]
- apiGroups: [""]
  resources: ["pods"]
  verbs: ["get", "list", "watch"]
- apiGroups: [""]
  resources: ["secrets"]         # for reading provider credentials
  verbs: ["get", "list", "watch"]
- apiGroups: ["kubevirt.io"]
  resources: ["virtualmachines", "virtualmachineinstances"]
  verbs: ["get", "list", "watch"]
- apiGroups: ["vrouter.kojuro.date"]
  resources: ["vrouterconfigs", "vroutertemplates", "vrouterparams",
              "vroutertargets", "vrouterbindings", "proxmoxclusters"]
  verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
- apiGroups: ["vrouter.kojuro.date"]
  resources: ["vrouterconfigs/status", "vrouterbindings/status",
              "proxmoxclusters/status", "vroutertargets/status"]
  verbs: ["get", "update", "patch"]
- apiGroups: ["vrouter.kojuro.date"]
  resources: ["vrouterconfigs/finalizers", "vrouterbindings/finalizers",
              "proxmoxclusters/finalizers"]
  verbs: ["update"]
```

**`pods/exec` verbs.** A WebSocket exec is an HTTP `GET` upgrade. The API server authorizes the request as `get` on `pods/exec` on every supported version. Since Kubernetes 1.35, the exec handler also checks `create` on `pods/exec` when the feature gate `AuthorizePodWebsocketUpgradeCreatePermission` is on: beta and on by default in 1.35, GA and locked on in 1.38 (source: `ExecREST.Connect` in `pkg/registry/core/pod/rest/subresources.go` at kubernetes/kubernetes v1.35.0, `versioned_feature_list.yaml`, issue kubernetes/kubernetes#133515). So Kubernetes 1.30 to 1.34 need `get`, and 1.35 and later need `get` and `create`. The operator ClusterRole and the remote identity therefore both carry `get` and `create` on `pods/exec`.

The operator's own cluster needs no extra rule for remote KubeVirt targets: the existing `secrets` get/list/watch rule covers reading the kubeconfig Secret and the metadata-only Secret watch.

**Remote KubeVirt identity**: the identity in a `kubevirt.kubeconfig` Secret (§9.6) needs these permissions in the remote cluster, in each namespace that holds a managed VM (a Role per namespace, or a ClusterRole):

```yaml
rules:
- apiGroups: ["kubevirt.io"]
  resources: ["virtualmachineinstances"]
  verbs: ["get"]            # IsVMRunning
- apiGroups: [""]
  resources: ["pods"]
  verbs: ["list"]           # find the virt-launcher pod by label kubevirt.io/created-by (§2.3)
- apiGroups: [""]
  resources: ["pods/exec"]
  verbs: ["get", "create"]  # virsh qemu-agent-command in the compute container
```

The first request to the remote cluster also runs API discovery (the controller-runtime REST mapper), which every authenticated identity may do by default.

The `/finalizers` update rule is only needed for the three CRDs whose controllers add/remove a finalizer (VRouterConfig, VRouterBinding, ProxmoxCluster — see §7). VRouterTarget, VRouterTemplate, and VRouterParams have no finalizer logic (nothing owns cascade-deletable children through them), so they carry no `/finalizers` rule. VRouterParams also has no status subresource, so it carries no `/status` rule either.

---

## 9. Go Types (kubebuilder)

CRD schemas are generated from Go structs via kubebuilder markers. Run `make manifests` to produce CRD YAML.

### 9.1 VRouterTemplate

```go
//+kubebuilder:object:root=true
//+kubebuilder:resource:shortName={vrtt,vroutertemplate}
type VRouterTemplate struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec VRouterTemplateSpec `json:"spec,omitempty"`
}

type VRouterTemplateSpec struct {
    // +optional
    Config string `json:"config,omitempty"`
    // +optional
    Commands string `json:"commands,omitempty"`
}
```

### 9.2 VRouterTarget

```go
//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:resource:shortName={vrt,vroutertarget}
type VRouterTarget struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec   VRouterTargetSpec   `json:"spec,omitempty"`
    Status VRouterTargetStatus `json:"status,omitempty"`
}

type VRouterTargetSpec struct {
    Provider ProviderConfig `json:"provider"`
    // +kubebuilder:pruning:PreserveUnknownFields
    // +kubebuilder:validation:Schemaless
    // +optional
    Params apiextensionsv1.JSON `json:"params,omitempty"`
}

type VRouterTargetStatus struct {
    // ProxmoxNode is the Proxmox cluster node currently hosting the VM.
    // Populated and kept up-to-date by ProxmoxClusterController.
    // +optional
    ProxmoxNode string `json:"proxmoxNode,omitempty"`
    // LastRebootTime is the start of the latest detected reboot, on the
    // operator clock. ProxmoxClusterController sets it when the guest uptime
    // is within 1.5× syncInterval; VRouterTargetController sets it when the
    // BootID of a remote KubeVirt VM changes (§7.6).
    // +optional
    LastRebootTime *metav1.Time `json:"lastRebootTime,omitempty"`
    // BootID is the guest boot ID read at the last successful poll. It is
    // set only for a VM in a remote KubeVirt cluster (experimental).
    // +optional
    BootID string `json:"bootID,omitempty"`
    // VMRunning reflects whether the target VM was observed as running during
    // the most recent poll by VRouterTargetController (§7.6; polls every 60s
    // via the provider's IsVMRunning, for any provider type), and is exposed
    // as a printer column.
    // +optional
    VMRunning bool `json:"vmRunning,omitempty"`
    // Conditions: Ready=False with reason UnresolvedReference while
    // provider.proxmox.clusterRef names another namespace, or while
    // provider.New refuses the target as invalid (an in-cluster KubeVirt
    // target whose kubevirt.namespace names another namespace) (§7.6); a
    // target that is used has no Ready condition.
    // +listType=map
    // +listMapKey=type
    // +optional
    Conditions []metav1.Condition `json:"conditions,omitempty"`
}
```

### 9.3 VRouterBinding

```go
//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:resource:shortName={vrb,vrouterbinding}
type VRouterBinding struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec   VRouterBindingSpec   `json:"spec,omitempty"`
    Status VRouterBindingStatus `json:"status,omitempty"`
}

type VRouterBindingSpec struct {
    // Deprecated: use TemplateRefs instead. If non-nil, prepended to TemplateRefs as highest priority.
    // +optional
    TemplateRef *NameRef `json:"templateRef,omitempty"`
    // TemplateRefs is an ordered list of templates to merge. Templates are applied in order;
    // later templates' config and commands are appended after earlier ones.
    // +optional
    TemplateRefs []NameRef `json:"templateRefs,omitempty"`
    // ParamsRefs is an ordered list of VRouterParams to merge, same-namespace only.
    // Later entries override earlier ones; the merged result is applied below
    // (i.e. is overridden by) this binding's own Params.
    // +optional
    ParamsRefs []NameRef `json:"paramsRefs,omitempty"`
    TargetRefs []NameRef `json:"targetRefs"`
    // Save controls whether the applied configuration is persisted, and is
    // propagated to the generated VRouterConfig.spec.save. Pointer bool so
    // an explicit `false` is honored — see VRouterConfigSpec.Save (§9.4).
    // +kubebuilder:default=true
    // +optional
    Save *bool `json:"save,omitempty"`
    // +kubebuilder:pruning:PreserveUnknownFields
    // +kubebuilder:validation:Schemaless
    // +optional
    Params apiextensionsv1.JSON `json:"params,omitempty"`
    // Rollout controls whether binding-driven VRouterConfig updates across
    // TargetRefs are staggered instead of all written in the same reconcile.
    // Absent (nil) is equivalent to RolloutModeDisabled. See §7.1.
    // +optional
    Rollout *RolloutSpec `json:"rollout,omitempty"`
}

// Rollout mode enum values for RolloutSpec.Mode.
const (
    RolloutModeDisabled       = "Disabled"
    RolloutModeWaitForApplied = "WaitForApplied"
    RolloutModeFixedInterval  = "FixedInterval"
)

type RolloutSpec struct {
    // +kubebuilder:validation:Enum=Disabled;WaitForApplied;FixedInterval
    // +kubebuilder:default=Disabled
    // +optional
    Mode string `json:"mode,omitempty"`
    // Used by mode WaitForApplied.
    // +kubebuilder:default="10s"
    // +optional
    PollInterval metav1.Duration `json:"pollInterval,omitempty"`
    // Used by mode WaitForApplied.
    // +kubebuilder:default="0s"
    // +optional
    WaitAfterApplied metav1.Duration `json:"waitAfterApplied,omitempty"`
    // Used by mode FixedInterval; required (> 0) when that mode is selected.
    // +optional
    WaitInterval metav1.Duration `json:"waitInterval,omitempty"`
}

// EffectiveMode returns RolloutModeDisabled for a nil RolloutSpec or an empty Mode field.
func (r *RolloutSpec) EffectiveMode() string { ... }

type VRouterBindingStatus struct {
    // +optional
    Conditions []metav1.Condition `json:"conditions,omitempty"`
    // Rollout records the serial rollout frontier: the last target whose
    // generated VRouterConfig was written by the rollout walk, and when.
    // Only meaningful when spec.rollout.mode is not Disabled.
    // +optional
    Rollout *RolloutStatus `json:"rollout,omitempty"`
}

type RolloutStatus struct {
    // +optional
    LastUpdatedTarget string `json:"lastUpdatedTarget,omitempty"`
    // +optional
    LastUpdateTime metav1.Time `json:"lastUpdateTime,omitempty"`
}
```

`RolloutSpec`/`RolloutStatus` and the rollout walk that consumes them are documented in full in §7.1 "Rollout modes".

### 9.4 VRouterConfig

```go
//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:resource:shortName={vrc,vrouterconfig}
//+kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
//+kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Applied")].reason`
//+kubebuilder:printcolumn:name="Target",type=string,JSONPath=`.spec.targetRef.name`
//+kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type VRouterConfig struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec   VRouterConfigSpec   `json:"spec,omitempty"`
    Status VRouterConfigStatus `json:"status,omitempty"`
}

type VRouterConfigSpec struct {
    // TargetRef references the VRouterTarget that describes the provider and router.
    TargetRef NameRef `json:"targetRef"`
    // Save controls whether the applied configuration is persisted so it survives
    // a reboot. Save is a pointer bool: nil (field absent) defaults to true via
    // +kubebuilder:default=true, but an explicit `false` is honored. A plain
    // `bool` cannot represent this — Go's JSON encoder omits a `false` value
    // when the field has `omitempty`, so the API server would re-apply the
    // default and silently turn an explicit `save: false` back into `true`.
    // +kubebuilder:default=true
    // +optional
    Save *bool `json:"save,omitempty"`
    // +optional
    Config string `json:"config,omitempty"`
    // +optional
    Commands string `json:"commands,omitempty"`
}

type VRouterConfigStatus struct {
    // +kubebuilder:validation:Enum=Pending;Applying;Applied;Failed
    // +kubebuilder:default=Pending
    Phase string `json:"phase,omitempty"`
    // +optional
    ExecPID int64 `json:"execPID,omitempty"`
    // ExecStartedTime records when the current execPID was dispatched, so the
    // controller can bound how long it polls before failing the config
    // instead of waiting forever (§7.2).
    // +optional
    ExecStartedTime *metav1.Time `json:"execStartedTime,omitempty"`
    // +optional
    LastAppliedTime *metav1.Time `json:"lastAppliedTime,omitempty"`
    // LastRebootHandledTime records the VRouterTarget.Status.LastRebootTime
    // value this config has already dispatched a reboot-forced apply attempt
    // for, so a single reboot forces at most one re-apply (§7.2) instead of
    // hot-looping when that attempt fails. For a remote KubeVirt target, the
    // later of that value and the dispatch time (§7.2 step 7).
    // +optional
    LastRebootHandledTime *metav1.Time `json:"lastRebootHandledTime,omitempty"`
    // +optional
    Message string `json:"message,omitempty"`
    // ObservedGeneration is the generation for which exec was last dispatched.
    // +optional
    ObservedGeneration int64 `json:"observedGeneration,omitempty"`
    // Conditions for kubectl wait support. The "Applied" condition is True
    // when phase=Applied for the dispatched generation, and False both when
    // phase=Failed and while a new generation/reboot-forced apply is in
    // flight (phase=Applying) — see §7.2.
    // +optional
    Conditions []metav1.Condition `json:"conditions,omitempty"`
}
```

### 9.5 Shared Types

```go
// NameRef is a reference to a resource by name. When Namespace is empty, the
// namespace of the referencing resource is used; a Namespace that names
// another namespace is rejected by the webhook and refused by the
// controllers (§6.2).
type NameRef struct {
    // +optional
    Namespace string `json:"namespace,omitempty"`
    Name      string `json:"name"`
}

// +kubebuilder:validation:Enum=kubevirt;proxmox;vrouter-daemon
type ProviderType string

const (
    ProviderKubeVirt      ProviderType = "kubevirt"
    ProviderProxmox       ProviderType = "proxmox"
    ProviderVRouterDaemon ProviderType = "vrouter-daemon"
)

type ProviderConfig struct {
    // +kubebuilder:default=kubevirt
    // +optional
    Type     ProviderType    `json:"type,omitempty"`
    // +optional
    KubeVirt *KubeVirtConfig `json:"kubevirt,omitempty"`
    // +optional
    Proxmox  *ProxmoxConfig  `json:"proxmox,omitempty"`
    // +optional
    Daemon   *DaemonConfig   `json:"daemon,omitempty"`
}

type SecretKeyRef struct {
    Name string `json:"name"`
    Key  string `json:"key"`
}

type SecretReference struct {
    Name string `json:"name"`
}
```

### 9.6 KubeVirt Types

```go
type KubeVirtConfig struct {
    Name string `json:"name"`
    // +optional
    Namespace string `json:"namespace,omitempty"`
    // +optional
    Kubeconfig *KubeconfigRef `json:"kubeconfig,omitempty"`
}

type KubeconfigRef struct {
    SecretRef SecretKeyRef `json:"secretRef"`
}
```

`kubeconfig` is optional. When it is omitted, the VM runs in the operator's own cluster, exactly as before the field was implemented. When it is set, the provider reaches the VM through the remote cluster that the kubeconfig names (§2.3), and `kubevirt.namespace` names a namespace in that remote cluster. `secretRef.name` and `secretRef.key` are both required (CRD schema and validating webhook, §6.2). The Secret is read through the manager client from the VRouterTarget's own namespace; there is no way to name a Secret in another namespace.

**Experimental.** KubeVirt in the same cluster as the operator is the main supported setup. Managing VMs in a remote KubeVirt cluster through `kubevirt.kubeconfig` is an experimental feature. The field and its behavior, including the restart detection by `status.bootID` (§7.6), can change in a later release without a deprecation period. Known limits: a restart of a remote VM is detected only by the 60s poll, so a config applies again up to one poll interval after the guest agent answers, and a guest without `/bin/cat` or `/proc/sys/kernel/random/boot_id` gets no restart detection.

**Kubeconfig rules.** The kubeconfig comes from a Secret that a namespace tenant controls, and the operator uses it inside its own pod. The provider therefore:

- parses the Secret data with `clientcmd.Load` and builds the `rest.Config` with a non-interactive client config. It uses no loading rules, so it reads no kubeconfig file and no `KUBECONFIG` or in-cluster service account settings. (The HTTP transport still follows the operator's own proxy environment variables, such as `HTTPS_PROXY`, unless the kubeconfig sets `proxy-url`);
- uses the `current-context` only. The current-context must be set and must exist; its context must name a cluster and a user, and both entries must exist. Each missing part is an error, and so is a cluster without `server`. A context without `user` is an error, so clientcmd can never merge in a `users` entry with an empty name;
- copies only that context, that cluster and that user into a new kubeconfig, and validates and builds from that copy, not from the original. Other entries are not checked and never reach the built config;
- accepts inline credentials only, and rejects these fields of the selected cluster and user, naming the field in the error: `exec` and `auth-provider` (would run a binary or a plugin in the operator pod), `tokenFile`, `client-certificate`, `client-key` and `certificate-authority` (would read a file in the operator pod, for example its own service account token). Use `token`, `client-certificate-data`, `client-key-data` and `certificate-authority-data` instead;
- checks the built `rest.Config` again: `ExecProvider` and `AuthProvider` must be nil, and `BearerTokenFile`, `CertFile`, `KeyFile` and `CAFile` must be empty. A failure is an error;
- allows `insecure-skip-tls-verify` and `proxy-url`.

#### 9.6.1 Remote client cache

`provider.KubeVirtClientCache` (`kubevirt.RemoteClientCache`) holds one client set per kubeconfig Secret, keyed by Secret namespace, name and key. `cmd/main.go` creates one cache and injects it into VRouterTargetReconciler and VRouterConfigReconciler (`KubeVirtClients` field); it is not a package global. On every `provider.New` for a remote target, the cache reads the Secret through the manager client and compares its `resourceVersion` with the stored one: equal returns the cached clients, different rebuilds them. One mutex covers the Secret read, the compare and the build (which makes no network call: the remote REST mapper is lazy), so a slow reconcile that read an older `resourceVersion` cannot store its clients over newer ones, and concurrent reconciles are safe. When the Secret is not found, the cache deletes the entry for that key, so a deleted Secret does not keep its clients alive. If `provider.New` gets a remote target but no cache, it returns an error instead of using the local cluster.

**Idle eviction.** Each entry records the time of its last use: a `Get` that returns it or builds it. The cache is also a manager Runnable (`cmd/main.go` adds it with `mgr.Add`). Every 5 minutes (`kubevirt.RemoteClientSweepInterval`) it removes the entries that no `Get` used for 10 minutes (`kubevirt.RemoteClientIdleTTL`), so an entry goes away 10 to 15 minutes after its last use. This covers the entries that no reconcile reaches any more: the target was deleted, its `kubeconfig.secretRef` now names another Secret or key, or no target refers to the Secret. VRouterTargetController gets the clients of each remote target at least once per 60s poll, so a target that exists keeps its entry, also through several failed polls. Targets that share one Secret share one entry, and any of them keeps it.

- Eviction only deletes the map entry; it closes nothing. A reconcile that already holds the clients keeps them until it returns, including an open pod exec (the exec opens its own WebSocket connection from `rest.Config` and closes it at the end). The garbage collector frees the client, clientset, REST mapper and `rest.Config` after the last holder returns. client-go shares HTTP transports by TLS settings; with the `ClientsAllowTLSCacheGC` feature gate (on by default), a transport that no client uses leaves client-go's transport cache by itself. Idle connections close after the transport's 90s `IdleConnTimeout`.
- The next `Get` after an eviction builds a new entry; the build makes no network call, and the first request runs the REST mapper discovery again. A user sees no status change.
- The sweep needs no leader election (`NeedLeaderElection` is false): it frees memory of its own process and writes nothing to the cluster, and a replica that is not the leader runs no reconcile, so its cache stays empty. It stops when the manager stops. The sweep and `Get` share the cache mutex.

**Remote timeouts.** The tenant chooses the remote server, and a blocked request holds a reconcile worker that targets in every namespace share, whatever the controller's worker count, so a server that accepts a connection and never answers must not hold it. The remote clients therefore carry these bounds (the local path has none of them, as before):

- 30s (`kubevirt.RemoteRequestTimeout`) bounds each API request, including the REST mapper's discovery requests, the VMI Get and the virt-launcher Pod List. It matches the Proxmox per-request HTTP timeout. With the endpoint state (§2.5, the default in `cmd/main.go`) the gate in `rest.Config.WrapTransport` applies it; `rest.Config.Timeout` would set `http.Client.Timeout`, whose error text replaces the `*endpoint.UnreachableError`. Without the endpoint state it is `rest.Config.Timeout`.
- 30s (`kubevirt.RemoteExecTimeout`) bounds each pod exec through a context deadline. `rest.Config.Timeout` does not apply to the exec stream. The exec uses WebSocket only (§2.3), and the deadline cancels it cleanly in every phase: the WebSocket dialer applies the deadline to the connect and the handshake, and after the upgrade the executor returns on the deadline and closes the connection. client-go's WebSocket heartbeat goroutine notices the closed connection at its next ping and exits within 5s; no goroutine stays behind. Each exec runs one short QGA command (one `virsh qemu-agent-command`), so 30s, the same bound as one Proxmox QGA API call, leaves ample margin.
- 1 MiB (`kubevirt.RemoteExecOutputLimit`) bounds the bytes kept from each of stdout and stderr of a remote pod exec, so a server that completes the upgrade and streams output until the timeout cannot exhaust the operator's memory. Passing the limit stops the exec at once with a "pod exec output too large" error. The largest legitimate output is one `guest-exec-status` reply that carries the apply script's base64-encoded output, which stays far below 1 MiB for a router config commit. The local path has no output limit.
- A consequence of the 1 MiB cap: base64 grows data by 4/3, so an apply script whose raw stdout and stderr together pass about 768 KiB makes the `guest-exec-status` reply pass the cap. On a remote cluster, the first status poll that finds the exec exited fails with the output-too-large error. The guest agent has given out the result with that reply and forgets the pid, so the next poll gets its unknown-pid error, which the provider reports as a lost result (§2.2): the controller dispatches the same configuration again, the new run gives the same output, and the third such dispatch ends in Failed with reason ResultLost. Keep `commands` output small on remote targets.
- Text from the router or a server goes into a status or condition message only in bounded form, with a "...(truncated, N bytes total)" marker: at most 2 KiB (`types.MaxEmbeddedText`) of a virsh stderr, a QGA error description, a unit substate or an apply script's stderr, and at most 8 KiB (`types.MaxStatusMessage`) for the whole VRouterConfig `status.message`, its `Applied` condition message, and the ProxmoxCluster `Synced` condition message. The CRD limits a condition message to 32768 characters, and the API server rejects a longer one, so the status write would fail.

`kubevirt.namespace` is optional and defaults to the VRouterTarget's own namespace when omitted (applied consistently by `provider.New`, and by the VMI-watch mapping functions in VRouterTargetController and VRouterConfigController). Without `kubeconfig` the VM is in the operator's own cluster, and the validating webhook rejects a value that differs from the VRouterTarget's own namespace (§6.2); `provider.New` refuses such a target too, with an error that wraps `types.ErrInvalidTarget`, for a target admitted before the webhook rule or with the webhooks off: the operator reaches the VM with its own cluster-wide permission, so another namespace would let a user of one namespace run the apply script as root in a VM of another namespace. With `kubeconfig` the value names a namespace of the remote cluster and any value is accepted.

### 9.7 Proxmox Types

```go
// ProxmoxConfig identifies a VM on a Proxmox cluster.
// Credentials and endpoint live in the referenced ProxmoxCluster resource.
type ProxmoxConfig struct {
    // VMID of the virtual machine on Proxmox.
    // +kubebuilder:validation:Minimum=100
    VMID int `json:"vmid"`
    // ClusterRef references a ProxmoxCluster resource that holds endpoint and credentials.
    // Namespace may be omitted; if set, it must be the namespace of the VRouterTarget.
    ClusterRef NameRef `json:"clusterRef"`
}
```

### 9.8 Daemon Types

```go
const ProviderVRouterDaemon ProviderType = "vrouter-daemon"

// DaemonConfig holds vrouter-daemon ControlService connection parameters.
type DaemonConfig struct {
    // Address is the gRPC endpoint of the vrouter-daemon ControlService
    // (e.g., "vrouter-server.default.svc:9090").
    Address string `json:"address"`
    // AgentID is the identifier of the target router agent.
    AgentID string `json:"agentID"`
    // TimeoutSeconds is the maximum time to wait for a config apply to complete.
    // +optional
    // +kubebuilder:default=60
    // +kubebuilder:validation:Minimum=1
    TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`
}
```

The vrouter-daemon provider targets bare metal or any VM without KubeVirt or Proxmox VE, via a gRPC agent that connects back to a server deployed in the cluster. See README.md for deployment and the required Redis-backed server component; it is otherwise out of scope for this design doc, which focuses on the operator's controller/webhook/CRD layer.

**Apply failures.** `ExecScript` runs the `ApplyConfig` call in the background; `GetExecStatus` reports its outcome once. A router that rejects the configuration is not an RPC error: the response carries the exit code of the agent's apply, and the controller marks the config Failed (reason ConfigFailed) as for the other providers. A failed RPC, or a response without a result from the agent, maps as follows (gRPC status codes of the vrouter-daemon ControlService v0.1.0):

| ApplyConfig outcome | Daemon meaning | Result |
|---|---|---|
| `InvalidArgument`, `FailedPrecondition`, `OutOfRange`, `PermissionDenied`, `Unauthenticated`, `Unimplemented` | the request is malformed (no agent ID or payload), not allowed, or the method is missing | Failed, reason ApplyRejected, no retry |
| `DeadlineExceeded` returned by the server | the agent sent no result within `timeoutSeconds`. The server then removes the request from the agent's queue: a request still queued never runs, but an agent that already took it may have run it or may still run it, and the answer does not say which | unconfirmed |
| `DeadlineExceeded` because the operator's own call deadline (`timeoutSeconds` + 10 s) passed | no answer at all. The server answers 10 s before this deadline, and a lost daemon pod closes the connection (`Unavailable`), so only a network path that drops the call without a reset gets here | unconfirmed |
| `ResourceExhausted` | the request size is checked before the call, so: a response over the client's 4 MiB receive limit (the apply ran), or an overloaded proxy | unconfirmed |
| response with `success` false and `exit_code` 0 | no ack from the agent: the server could not send the configuration, or the agent stream ended, possibly after the agent ran the apply (the agent sets `success` whenever its apply exits 0, and exit code -1 on its own errors) | unconfirmed |
| `Unavailable`, `NotFound`, `Internal`, `Aborted`, `Canceled`, `Unknown`, every other code, a non-gRPC error | the server, its Redis broker, the agent connection or the network failed | retry: Pending, reason DaemonUnavailable, no bound |
| response with `exit_code` ≠ 0 | the router rejected the configuration | Failed, reason ConfigFailed |

"Unconfirmed" means the operator cannot know whether the agent ran the apply. The config goes back to Pending (reason ApplyUnconfirmed) and is dispatched again, at most 3 times in total for one generation; the third unconfirmed outcome marks it Failed (reason ApplyUnconfirmed) with a message that the router may have applied the configuration. The bound stops a loop such as a configuration that cuts the agent's management path: with the agent's rollback on disconnect, every dispatch applies it, loses the stream and rolls it back. The count is kept in memory per config and keyed on the generation alone: a spec change starts it again. It is not keyed on the reboot stamp of the dispatch, because a dispatch to a remote KubeVirt target stamps its own dispatch time, and such a key would start the count again on every retry. The count is removed after the status write of a recorded result, a Failed config or a target conflict (the config is no longer dispatched) succeeds, and when the config is deleted or no longer found; a failed write keeps it, so the next reconcile still counts the dispatches made so far. A reboot that dispatches an Applied or Failed config again therefore starts at zero. An operator restart loses the count, which allows more retries.

The status message carries the gRPC code and the daemon's text, cut to 2048 bytes inside the message. The provider reports a retried failure as soon as its call ends. The controller then holds the next dispatch of the generation for 30 seconds (see "Retry interval"), which bounds the retries to one `ApplyConfig` call per config every 30 seconds; the rate does not grow, and for an unavailable daemon the retries do not end. The hold is set before the status write of the reset, so a reset lost to a write conflict keeps it. `IsVMRunning` calls `IsConnected` under a 5s deadline (the server answers it from memory). `Unavailable` (a refused or lost connection) or `DeadlineExceeded` (no answer) of that call holds the daemon address (§2.5): the config waits with reason EndpointUnreachable, without a reconcile error and without a dispatch. Any other status of `IsConnected` is an answer and is returned as a reconcile error, as before. A failure of `ApplyConfig` after the dispatch is DaemonUnavailable (table above), not EndpointUnreachable. The daemon API has no field that says whether the agent started the apply, so no daemon answer proves that an apply ran too long: the operator's reason ApplyTimeout comes only from its own 5-minute bound on an exec without a result, which a vrouter-daemon target reaches only with `timeoutSeconds` above 290. A retry cannot overlap a running apply, because the agent handles one apply at a time; the risk of a retry is a second run after the first.

**Exec handles.** The handle that `ExecScript` returns names an entry of an in-memory registry of the operator process. Each process starts its handle counter at a random value from `crypto/rand`, at least 2^32 and below 2^32 + 2^51, so a handle stays below 2^53 and a JSON client reads `status.execPID` without loss, and a handle that an earlier process stored in a status does not name an entry of the new process. Each entry also keeps the agent ID and the daemon address of its apply: `GetExecStatus` for a handle that this process did not give out, or gave out for an apply to another agent or address, reports a lost result (`ErrExecResultLost`) and leaves the entry for its own target. An entry whose call has ended is removed 30 minutes later if no poll read it (a config deleted during the apply, a dropped handle, a lost dispatch record); the time is longer than the 5-minute apply timeout plus the poll interval and the 1000-second maximum backoff of the controller. The removal runs at each `ExecScript` and `GetExecStatus` call.

**Here-document guard.** The operator sends `config` and `commands` unchanged; the agent renders the apply script. The agent of vrouter-daemon v0.1.0 (`internal/agent/initconfig.go`) writes `config` into a here-document with the fixed delimiter `VYOS_CONFIG_EOF` (`load /dev/stdin <<'VYOS_CONFIG_EOF'`), unlike the random delimiter of the KubeVirt and Proxmox script (§7.4). A config line that ends this here-document early would make the agent run the lines after it as shell commands, as root on the router. This is a fault of the agent; until the agent uses a random delimiter, the provider guards against it. `ExecScript` sends no `ApplyConfig` call for a config with a line that equals `VYOS_CONFIG_EOF` once its NUL bytes are removed (bash drops every NUL byte of a script it reads); the last line counts also without a newline, because the agent writes one after the config. A line with a leading space or tab, a trailing space, or a carriage return does not end the here-document (the delimiter is quoted and the agent does not use `<<-`), so it is sent. The handle of a refused config gives `ErrApplyRejected`: the config is marked Failed (reason ApplyRejected) with a message that gives the line number and the cause, not the config. `commands` is not checked: the agent writes it as plain lines of the script, not into the here-document.

**`save`.** The agent of vrouter-daemon v0.1.0 always ends its apply script with `save`, and `ApplyConfig` has no field for it. The provider does not use the `save` argument of `ExecScript`, so `spec.save: false` has no effect for this provider: the configuration is always saved.

Accepted risk: `Internal` from the server can follow a run that the agent already did. The server answers `Internal` when its Redis broker fails, or when it cannot decode the result, while it waits for the result of a request that the agent has taken. `Internal` is in the unavailable class, so the config is dispatched again every 30 seconds without a bound, and the same configuration can be applied again on each retry. The other causes of `Internal` (the connection check, a Redis failure before the request is queued) are far more common and need the unbounded retry, and the answer does not tell them apart.

### 9.9 ProxmoxCluster Types

```go
//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:resource:shortName={pxc,proxmoxcluster}
//+kubebuilder:printcolumn:name="Endpoint",type=string,JSONPath=`.spec.endpoints[0]`
//+kubebuilder:printcolumn:name="LastSync",type=date,JSONPath=`.status.lastSyncTime`
//+kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type ProxmoxCluster struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec   ProxmoxClusterSpec   `json:"spec,omitempty"`
    Status ProxmoxClusterStatus `json:"status,omitempty"`
}

type ProxmoxClusterSpec struct {
    // Endpoints tried in order until one responds (HA cluster support).
    // Validated non-empty by the validating webhook (§6.2).
    Endpoints []string `json:"endpoints"`
    // Reference to a Secret containing api-token-id and api-token-secret.
    // CredentialsRef.Name validated non-empty by the validating webhook (§6.2).
    CredentialsRef SecretReference `json:"credentialsRef"`
    // +kubebuilder:default=false
    // +optional
    InsecureSkipTLSVerify bool `json:"insecureSkipTLSVerify,omitempty"`
    // SyncInterval controls poll frequency. Validated > 0 by the validating
    // webhook (§6.2); a non-positive value would otherwise make the
    // controller re-sync on every reconcile instead of waiting.
    // +kubebuilder:default="60s"
    // +optional
    SyncInterval metav1.Duration `json:"syncInterval,omitempty"`
    // CheckGuestUptime is a pointer bool so an explicit `false` is honored
    // (nil defaults to true) — same rationale as VRouterConfigSpec.Save (§9.4).
    // +kubebuilder:default=true
    // +optional
    CheckGuestUptime *bool `json:"checkGuestUptime,omitempty"`
}

type ProxmoxClusterStatus struct {
    // Last successful poll.
    // +optional
    LastSyncTime *metav1.Time `json:"lastSyncTime,omitempty"`
    // Start of the last poll, successful or not; gates the next poll (§7.3).
    // +optional
    LastAttemptTime *metav1.Time `json:"lastAttemptTime,omitempty"`
    // +optional
    Conditions []metav1.Condition `json:"conditions,omitempty"`
}
```

### 9.10 Constants

```go
const (
    FinalizerName = "vrouter.kojuro.date/finalizer"
    LabelBinding  = "vrouter.kojuro.date/binding"
    LabelTarget   = "vrouter.kojuro.date/target"
)

// VRouterConfig phase constants.
const (
    PhasePending  = "Pending"
    PhaseApplying = "Applying"
    PhaseApplied  = "Applied"
    PhaseFailed   = "Failed"
)

const ConditionApplied       = "Applied"       // VRouterConfig
const ConditionApplyDeferred = "ApplyDeferred" // VRouterConfig
const ConditionReady         = "Ready"         // VRouterBinding, VRouterTarget

// Reason of Applied=False on a VRouterConfig, and of Ready=False on a
// VRouterBinding, when an older VRouterConfig uses the same VRouterTarget.
const ReasonTargetConflict = "TargetConflict"

// Reason of Ready=False on a VRouterBinding when the controller cannot use
// one of its references (§7.1), of Ready=False on a VRouterTarget that the
// controllers do not use (§7.6), and of Applied=False on a VRouterConfig
// whose targetRef or target cannot be used (§7.2).
const ReasonUnresolvedReference = "UnresolvedReference"

// Reason of Ready=False on a VRouterBinding when a VRouterConfig with a
// generated name exists and the binding does not control it (§7.1).
const ReasonConfigNotControlled = "ConfigNotControlled"
```

The other reasons are constants of `internal/controller` (§7.1, §7.2, §7.3).

### 9.11 QGA Constants

```go
const (
    // Apply script file per dispatch: ScriptDir/ScriptPrefix<hex>ScriptSuffix (NewScriptPath)
    ScriptDir    = "/root"
    ScriptPrefix = "vrouter-apply-"
    ScriptSuffix = ".sh"
    // Part files of the transfer: ScriptDir/ScriptPrefix<hex>.<NNNN>PartSuffix (Transfer.PartPath)
    PartSuffix = ".part"

    MaxScriptBytes         = 256 << 10        // size limit of a rendered apply script
    TransferTimeout        = 60 * time.Second // bound of the guest calls of one transfer
    CleanupTimeout         = 10 * time.Second // bound of each removal after a failed transfer

    LegacyScriptPath   = "/tmp/vrouter-apply.sh" // removed by the stale-file sweep
    StaleScriptMinutes = 60
    ApplyLockPath      = "/run/vrouter-apply.lock" // guest lock of the apply script (§7.4)
)
```

QGA command templates: `CmdPing`, `CmdFileOpen`, `CmdFileWrite`, `CmdFileClose`, `CmdExecStatus`; `GuestExec(argv, capture)` builds a `guest-exec` command for an argument list (the start and the removal of a transfer, and on KubeVirt the guest commands below). Guest commands as argument lists: `OSReleaseCommand`, `ServiceSubStateCommand(unit)`, `BootIDCommand` (reads `BootIDPath` and `/proc/uptime`; `ParseBootID` parses its output). The router service unit comes from the guest OS flavor (`internal/provider/flavor`).

### 9.12 VRouterParams Types

```go
//+kubebuilder:object:root=true
//+kubebuilder:resource:shortName={vrtp,vrouterparams}
type VRouterParams struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    Spec VRouterParamsSpec `json:"spec,omitempty"`
}

type VRouterParamsSpec struct {
    // +kubebuilder:pruning:PreserveUnknownFields
    // +kubebuilder:validation:Schemaless
    // +optional
    Params apiextensionsv1.JSON `json:"params,omitempty"`
}
```

VRouterParams has no `Status` type and no `+kubebuilder:subresource:status` marker — it is a pure data object, consumed only by BindingController (§7.1) via `VRouterBindingSpec.ParamsRefs` (§9.3) and merged with `MergeParamsLayers` (§4.1/§4.2).

---

## 10. CRD Relationship Diagram

```
ProxmoxCluster ──clusterRef──→ VRouterTarget ←──targetRefs──  VRouterBinding ──templateRefs──→ VRouterTemplate(s)
(endpoints +                   (provider + params)                    (combine + common params)    (template logic)
 credentials)                        │                                │
      │                              │                          paramsRefs
      │                              │                                │
      │                              │                                ▼
      │                              │                          VRouterParams(s)
      │                              │                          (lowest-priority params
      │                              │                           layer, §4.1)
ProxmoxCluster                BindingController
Controller                    render per router
(polls node                          │ ownerRef + targetRef label
 & reboot)                           ▼
      │                       VRouterConfig (per router)
      └─ status.proxmoxNode   ├── spec.targetRef → VRouterTarget
         status.lastRebootTime├── spec.config     (rendered config.boot)
                              └── spec.commands   (rendered set commands)
                                         │
                                  VRouterController
                                  dispatch ExecScript(config, commands, save)
                                  (provider renders script, writes + execs it)
                                         │
                              ┌──────────┴──────────┐
                              ▼                     ▼
                        KubeVirt Provider     Proxmox Provider
                   pod exec (WebSocket) → QGA  REST API → QGA
                              │                     │
                              ▼                     ▼
                        VirtualMachine        Proxmox VM
                        (VyOS applied)        (VyOS applied)
```

---

## 11. Direct VRouterConfig Usage (Without Template)

Template/Binding is optional. A single router can be configured directly by creating a VRouterConfig:

```yaml
apiVersion: vrouter.kojuro.date/v1
kind: VRouterConfig
metadata:
  name: vyos-router-a-config
spec:
  targetRef:
    name: vyos-router-a-target     # references a VRouterTarget
  save: true              # optional, defaults to true
  commands: |
    set interfaces ethernet eth0 address 10.0.0.1/24
    set protocols bgp 65001 parameters router-id 10.0.0.1
```

---

## 12. Dependencies

| Package | Purpose |
|---------|---------|
| `k8s.io/client-go` | Pod exec (WebSocket), Kubernetes API |
| `kubevirt.io/api` | VMI type definitions (KubeVirt provider) |
| `k8s.io/apimachinery` | ObjectMeta |
| `k8s.io/apiextensions-apiserver` | apiextensionsv1.JSON |
| `github.com/Masterminds/sprig/v3` | Template functions |
| `dario.cat/mergo` | Params deep merge |
| `sigs.k8s.io/controller-runtime` | Controller framework |
