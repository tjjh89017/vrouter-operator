# vRouter-Operator

A Kubernetes Operator that manages the virtual router configuration running on KubeVirt, Proxmox VE, or bare-metal via the vrouter-daemon gRPC agent. Configuration is delivered via QEMU Guest Agent (QGA) over a virtio channel or gRPC - no network reachability or sidecar injection required.

vRouter-Operator is a community project for managing virtual routers across Kubernetes/KubeVirt, Proxmox VE, and bare-metal deployments. Supported guest OSes are [VyOS](https://vyos.io/) and [DozenOS](https://dozenos.github.io/dozenos-nightly-build/) — see [Guest OS Support](#guest-os-support).

## Demo

YouTube: [https://www.youtube.com/watch?v=RsieH9gFU4I](https://www.youtube.com/watch?v=RsieH9gFU4I)

[![vRouter-Operator-Demo](http://img.youtube.com/vi/RsieH9gFU4I/0.jpg)](https://www.youtube.com/watch?v=RsieH9gFU4I "vRouter-Operator Demo")

---

## Talks

**DevConf.cz 2026** — *vRouter-Operator: Bringing GitOps and IaC to Virtual Network Functions in Kubernetes*

- Recording: [https://www.youtube.com/watch?v=yQsc4NWkfoI](https://www.youtube.com/watch?v=yQsc4NWkfoI)
- Slides: [https://speakerdeck.com/tjjh89017/devconf-dot-cz-2026-vrouter-operator-bringing-gitops-and-iac-to-virtual-network-functions-in-kubernetes](https://speakerdeck.com/tjjh89017/devconf-dot-cz-2026-vrouter-operator-bringing-gitops-and-iac-to-virtual-network-functions-in-kubernetes)

[![DevConf.cz 2026 talk](http://img.youtube.com/vi/yQsc4NWkfoI/0.jpg)](https://www.youtube.com/watch?v=yQsc4NWkfoI "DevConf.cz 2026 — vRouter-Operator")

---

## How It Works

```
ProxmoxCluster ──clusterRef──→ VRouterTarget ←──── VRouterBinding ──── VRouterTemplate
(endpoints +                   (provider +          (bind template       (config/commands
 credentials)                   params)              to targets)          template text)
      │                              │
ProxmoxCluster                VRouterTarget
Controller                    Controller
(polls node,                  (polls IsVMRunning every 60s,
 reboot detect,                updates status.vmRunning,
 unreachable →                 VMI watch for KubeVirt instant detect)
 vmRunning=false)                    │
      │                        status.vmRunning change
      └─ status.proxmoxNode    → triggers VRouterConfig reconcile
         status.lastRebootTime
                                     │
                              VRouterConfig Controller
                              → resolve VRouterTarget (provider info)
                              → check VM running (skip if stopped)
                              → wait for the router's config service to be ready
                              → deliver config via QGA or gRPC
                              → update status (phase, conditions)
```

### CRDs

| CRD | Short name | Purpose |
|-----|-----------|---------|
| `VRouterTemplate` | `vrtt` | Go `text/template` config/command template |
| `VRouterTarget` | `vrt` | Target VM + provider config + default params |
| `VRouterBinding` | `vrb` | Binds a template to one or more targets |
| `VRouterParams` | `vrtp` | Reusable, schemaless params block merged in via a binding's `paramsRefs` |
| `VRouterConfig` | `vrc` | Final rendered config applied to one router (auto-generated or direct) |
| `ProxmoxCluster` | `pxc` | Centralised Proxmox endpoint + credentials (Proxmox provider only) |

---

## Prerequisites

- Kubernetes cluster, version 1.30 or later. The `kubevirt` provider runs commands in the guest through the WebSocket pod exec protocol (`v5.channel.k8s.io`), which the API server serves by default from 1.30 (feature gate `TranslateStreamCloseWebsocketRequests`: alpha in 1.29, beta and on by default in 1.30, GA in 1.38). The same minimum applies to a remote KubeVirt cluster. The operator needs `get` and `create` on `pods/exec`.
  - KubeVirt installed for the `kubevirt` provider (tested on Harvester), either in the operator's cluster or in a remote cluster reached through a kubeconfig Secret. The operator also starts on a cluster without KubeVirt; it then turns off its local VMI watch, so restart it after you install KubeVirt there
  - Proxmox VE cluster accessible for the `proxmox` provider
  - [vrouter-daemon](https://github.com/tjjh89017/vrouter-daemon) deployed for the `vrouter-daemon` provider
- cert-manager (for webhook TLS)
- A router VM image with `qemu-guest-agent` installed (no `cloud-init` needed) — required for the `kubevirt` and `proxmox` providers, which deliver configuration over QGA. See [docs/SPEC.md §7.4-7.5](docs/SPEC.md) for exactly how config is applied inside the guest.

---

## Installation

### Prerequisites

- Kubernetes 1.30+ (the operator needs the WebSocket pod exec protocol; see [Prerequisites](#prerequisites))
- [cert-manager](https://cert-manager.io/docs/installation/) installed (required for webhook TLS)
  ```bash
  kubectl apply -f https://github.com/cert-manager/cert-manager/releases/latest/download/cert-manager.yaml
  kubectl wait --for=condition=Available deployment --all -n cert-manager --timeout=120s
  ```

### Helm (recommended)

```bash
helm install vrouter-operator ./charts/vrouter-operator \
  --namespace vrouter-system --create-namespace
```

#### Common values overrides

```bash
# Pin to a specific image tag
helm install vrouter-operator ./charts/vrouter-operator \
  --namespace vrouter-system --create-namespace \
  --set controllerManager.manager.image.tag=1.3.2

# Pull from a private registry
helm install vrouter-operator ./charts/vrouter-operator \
  --namespace vrouter-system --create-namespace \
  --set imagePullSecrets[0].name=my-registry-secret
```

#### Upgrade

```bash
helm upgrade vrouter-operator ./charts/vrouter-operator \
  --namespace vrouter-system
```

Upgrade the CRDs together with the operator. The chart carries the CRDs as templates, so `helm upgrade` updates them. If you install the CRDs another way, apply the CRDs of the new release with the operator. An older CRD drops new status fields, such as `status.bootID`, without an error.

#### Uninstall

The chart keeps the CRDs on `helm uninstall` (`helm.sh/resource-policy: keep`): deleting a CRD deletes every object of it, and an object with a finalizer then stays in deletion, because the operator that removes the finalizer is gone. Uninstall in this order:

1. Delete the custom resources while the operator still runs, so it removes their finalizers. Delete the bindings and configs first: the webhook rejects the delete of a VRouterTarget or VRouterParams that a binding or config still references. `kubectl delete` waits until the objects are gone.
   ```bash
   kubectl delete vrouterbindings,vrouterconfigs --all --all-namespaces
   kubectl delete vroutertargets,vrouterparams,vroutertemplates,proxmoxclusters --all --all-namespaces
   ```
2. Uninstall the release:
   ```bash
   helm uninstall vrouter-operator --namespace vrouter-system
   ```
3. Delete the CRDs by hand if you no longer want them:
   ```bash
   kubectl delete crd vrouterbindings.vrouter.kojuro.date vrouterconfigs.vrouter.kojuro.date \
     vroutertargets.vrouter.kojuro.date vroutertemplates.vrouter.kojuro.date \
     vrouterparams.vrouter.kojuro.date proxmoxclusters.vrouter.kojuro.date
   ```

The kept CRDs still carry the Helm release annotations (`meta.helm.sh/release-name`, `meta.helm.sh/release-namespace`). A later `helm install` with the same release name and namespace takes them over. An install under another release name or namespace fails Helm's ownership check until you change these annotations or delete the CRDs.

Charts up to 0.3.2 also installed a cert-manager Certificate `<release>-metrics-certs` that nothing used. `helm upgrade` to a later chart deletes it, but its Secret `metrics-server-cert` stays in the release namespace; delete it by hand:

```bash
kubectl delete secret metrics-server-cert --namespace vrouter-system --ignore-not-found
```

### Kustomize / raw manifests

```bash
make install          # install CRDs into current cluster
make deploy           # deploys ghcr.io/tjjh89017/vrouter-operator:latest by default
# or pin a version:
make deploy IMG=ghcr.io/tjjh89017/vrouter-operator:1.3.2
```

### Single YAML

```bash
make build-installer IMG=ghcr.io/tjjh89017/vrouter-operator:1.3.2   # writes dist/install.yaml
kubectl apply -f dist/install.yaml
```

---

## Quick Start

### 1. Install the operator

```bash
helm install vrouter-operator ./charts/vrouter-operator \
  --namespace vrouter-system --create-namespace
```

### 2. Create a VRouterTemplate

Define config/commands using Go `text/template` syntax with [sprig](https://masterminds.github.io/sprig/) functions:

```yaml
apiVersion: vrouter.kojuro.date/v1
kind: VRouterTemplate
metadata:
  name: hostname-template
  namespace: default
spec:
  commands: |
    set system host-name '{{ .hostname }}'
```

### 3. Create a VRouterTarget

**KubeVirt:**

```yaml
apiVersion: vrouter.kojuro.date/v1
kind: VRouterTarget
metadata:
  name: router-kubevirt
  namespace: default
spec:
  provider:
    type: kubevirt
    kubevirt:
      name: router-kubevirt   # VirtualMachine name
      namespace: default
  params:
    hostname: "my-router"
```

> **Experimental.** KubeVirt in the same cluster as the operator is the main supported setup. Managing VMs in a remote KubeVirt cluster through `kubevirt.kubeconfig` is an experimental feature: the field and its behavior, including the restart detection below, can change in a later release without a deprecation period.
>
> **Restart of a remote VM.** No VMI event reaches the operator from a remote cluster, so the `VRouterTarget` controller polls. On each 60-second poll of a running remote VM it reads the guest boot ID (`/proc/sys/kernel/random/boot_id`) with one guest call, and records it in `status.bootID`. When the ID changes, it sets `status.lastRebootTime`, and the active `VRouterConfig` of the target is applied once again, unless it already applied in the new boot. A config that a target conflict blocks is not applied. This matters for `save: false`, where the router boots with its saved configuration. The delay is up to one poll interval after the guest agent answers again. The first boot ID that a target records (a new target, or the first poll after an upgrade) causes no apply, unless a config of the target was dispatched by this operator version before that boot started: then the guest restarted before the first successful read, and the config applies once again. The in-cluster KubeVirt path does not read the boot ID, because it watches the VMIs. Not covered: a guest without `/bin/cat` or the boot ID file (detection stays off), several restarts between two polls count as one, and a restart between the last poll of an older operator version and the first poll after the upgrade is not detected.
>
> **Upgrade the CRDs with the operator.** An operator of this version with older CRDs loses `status.bootID` on every write, because the API server drops the unknown field. Every poll is then a first boot ID, and detection falls back to comparing the dispatch time of the configs with the boot time computed on that poll: a restart after a dispatch still sets `status.lastRebootTime` and applies the config once. This is less exact. A long pause of the VM, a leader change to a node whose clock is ahead, or a slow read can each move the computed boot time past a dispatch and cause one extra apply, which loads the same full configuration again.
>
> **Scale of the remote poll.** These are estimates, not measurements. Before this change, a poll of a running remote target made one VMI Get. Now it makes a VMI Get, a virt-launcher Pod List and two pod execs, about 0.3 to 1 second. A guest agent that does not answer costs up to 10 seconds, the bound of the boot ID read. The `VRouterTarget` controller has one worker for all targets: local, remote and Proxmox. With about 60 to 120 running remote targets, or about 6 guests that do not answer, one round of polls takes longer than 60 seconds. The poll period of every target then grows to the length of the round. Restart detection of remote targets is late by that time, and `vmRunning` of local and Proxmox targets is updated late. The queue does not grow, because it holds each target once.

**KubeVirt in another cluster:** set `kubevirt.kubeconfig.secretRef` to a Secret in the VRouterTarget's namespace that holds a kubeconfig for the remote cluster. `kubevirt.namespace` then names a namespace in the remote cluster. The operator uses the kubeconfig's `current-context` and accepts inline credentials only (`token`, `client-certificate-data`, `client-key-data`, `certificate-authority-data`); `exec`, `auth-provider` and file-path fields are rejected. The remote identity needs `get` on `virtualmachineinstances`, `list` on `pods` and `get` plus `create` on `pods/exec` in the VM's namespace. Like the local cluster, the remote cluster must run Kubernetes 1.30 or later (see Prerequisites). See [docs/SPEC.md §9.6](docs/SPEC.md) and §8.

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: remote-kubevirt
  namespace: default
stringData:
  kubeconfig: |
    apiVersion: v1
    kind: Config
    current-context: remote
    contexts:
    - name: remote
      context: {cluster: remote, user: vrouter-operator}
    clusters:
    - name: remote
      cluster:
        server: https://remote-cluster.example.com:6443
        certificate-authority-data: <base64 CA>
    users:
    - name: vrouter-operator
      user:
        token: <service account token>
---
apiVersion: vrouter.kojuro.date/v1
kind: VRouterTarget
metadata:
  name: router-remote
  namespace: default
spec:
  provider:
    type: kubevirt
    kubevirt:
      name: router-kubevirt
      namespace: routers        # namespace in the remote cluster
      kubeconfig:
        secretRef:
          name: remote-kubevirt
          key: kubeconfig
```

**Proxmox VE** (requires a `ProxmoxCluster`, see below):

```yaml
apiVersion: vrouter.kojuro.date/v1
kind: VRouterTarget
metadata:
  name: router-proxmox
  namespace: default
spec:
  provider:
    type: proxmox
    proxmox:
      vmid: 121
      clusterRef:
        name: pve-cluster
        namespace: default
  params:
    hostname: "my-router"
```

**vrouter-daemon** (bare metal or any VM with daemon installed):

```yaml
apiVersion: vrouter.kojuro.date/v1
kind: VRouterTarget
metadata:
  name: router-daemon
  namespace: default
spec:
  provider:
    type: vrouter-daemon
    daemon:
      address: "vrouter-daemon.vrouter-system.svc:50052"
      agentID: "7dea4734a47e49b0952457b684587e7c"
  params:
    hostname: "my-router"
```

### 4. Create a VRouterBinding

Bind one or more templates to one or more targets:

```yaml
apiVersion: vrouter.kojuro.date/v1
kind: VRouterBinding
metadata:
  name: hostname-binding
  namespace: default
spec:
  templateRefs:                    # ordered list; config/commands concatenated in order
    - name: hostname-template
  save: true          # persist config after commit (default: true)
  targetRefs:
    - name: router-kubevirt
    - name: router-proxmox
    - name: router-daemon
```

The operator will automatically create a `VRouterConfig` for each target and apply it to the VM via QGA or gRPC.

Each apply loads the full router configuration, so a target takes exactly one `VRouterConfig`. If two bindings list the same target (or a binding and a direct `VRouterConfig` use it), only the oldest `VRouterConfig` of the target is applied. The other one stays `Pending` with reason `TargetConflict`, its binding shows `Ready=False` with the same reason, and it is applied by itself when the older one is deleted. The validating webhook warns about this case but does not reject it. See `docs/SPEC.md` §7.2 "One VRouterConfig per target".

### 5. Check status

```bash
kubectl get vrc                  # or: kubectl get vrouterconfig
kubectl get vrt                  # check vmRunning column
kubectl get vrb                  # or: kubectl get vrouterbinding
kubectl wait vrc/hostname-binding.router-kubevirt --for=condition=Applied
```

A config whose Proxmox API, remote API server (experimental) or vrouter-daemon address does not answer stays `Pending` with reason `EndpointUnreachable` in its `Applied` and `ApplyDeferred` conditions; it is not marked Failed and is applied when the endpoint answers again. The message names the endpoint, since when it has not answered, and why (for example `connection refused` or `no answer within 30s`). Calls to such an endpoint fail at once; the poll of the VRouterTarget probes it every 15 s to 2 min, so configs on other endpoints are not held up, and a config continues within 15 s after a probe got an answer. The operator log has one line when an endpoint stops answering and one when it answers again.

---

## Proxmox Provider

The Proxmox provider uses the Proxmox REST API to communicate with VMs via QEMU Guest Agent.

### ProxmoxCluster

`ProxmoxCluster` centralises endpoint and credential configuration for a Proxmox VE cluster. All `VRouterTarget` resources on the same cluster share one `ProxmoxCluster` instead of repeating credentials per target.

The controller polls `/cluster/resources` on `syncInterval` and writes the resolved node name into `VRouterTarget.status.proxmoxNode`, eliminating per-operation node-lookup API calls.

If the Proxmox API is unreachable (e.g. network issue), the controller treats all associated VMs as stopped (`status.vmRunning=false`) and retries after `syncInterval`.

```yaml
apiVersion: vrouter.kojuro.date/v1
kind: ProxmoxCluster
metadata:
  name: pve-cluster
  namespace: default
spec:
  endpoints:
    - "https://192.168.1.10:8006"
  credentialsRef:
    name: proxmox-credentials   # Secret with api-token-id and api-token-secret
  insecureSkipTLSVerify: false
  syncInterval: "60s"
  checkGuestUptime: true        # detect guest-initiated reboots via QGA (default: true)
```

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: proxmox-credentials
  namespace: default
stringData:
  api-token-id: "user@pam!token-name"
  api-token-secret: "<token-secret>"
```

### Reboot detection

| Scenario | Detection |
|----------|-----------|
| Proxmox stop → start (hard restart) | Proxmox uptime resets → detected automatically |
| Guest `reboot` command (soft reboot) | Detected via `checkGuestUptime: true` (default); reads `/proc/uptime` via QGA |

For KubeVirt in a remote cluster (experimental), see the restart detection note in the KubeVirt section.

When a reboot is detected, `VRouterTarget.status.lastRebootTime` is updated and the `VRouterConfig` controller forces a re-apply on the next reconcile.

### Check sync status

```bash
kubectl wait --for=condition=Synced proxmoxcluster/pve-cluster --timeout=120s
kubectl get vrt router-proxmox -o jsonpath='{.status.proxmoxNode}'
```

---

## vrouter-daemon Provider

The `vrouter-daemon` provider enables managing virtual routers on **bare metal or any VM** without KubeVirt or Proxmox VE. It uses the [vrouter-daemon](https://github.com/tjjh89017/vrouter-daemon) gRPC agent, which runs on the router host and connects back to a server deployed in Kubernetes.

### Architecture

```
vrouter-operator               vrouter-server (k8s)
┌──────────────┐               ┌──────────────────────────────┐
│  Controller  │   gRPC        │  ControlService (port 50052) │
│       │      │──────────────→│         │                    │
│  gRPC Client │               │    Redis (broker + registry) │
└──────────────┘               │         │                    │
                               │  AgentService (port 50051)   │
                               └─────────┬────────────────────┘
                                         │ gRPC bidir stream
                                   ┌───────┴───────┐
                                   │ router agents │  (bare metal)
                                   └───────────────┘
```

- **vrouter-server** — runs in Kubernetes; two services:
  - `ControlService` (ClusterIP `:50052`) — operator-facing: `IsConnected`, `ApplyConfig`
  - `AgentService` (NodePort `30051`) — agent-facing bidirectional stream
- **vrouter-agent** — runs on router host; connects to `AgentService` and executes config pushes locally
- **Redis** (HA via Sentinel) — brokers config payloads between server replicas and agents

### Deploy vrouter-server

```bash
kubectl apply -f deploy/kubernetes/namespace.yaml
kubectl apply -f deploy/kubernetes/redis-ha.yaml
kubectl apply -f deploy/kubernetes/vrouter-daemon.yaml
```

Creates in `vrouter-system` namespace: Redis HA (3+3 Sentinel), vrouter-daemon deployment (2 replicas), ClusterIP service for the operator, NodePort service for agents.

### Install vrouter-agent on the router host

Download the `.deb` from the [latest release](https://github.com/tjjh89017/vrouter-daemon/releases/latest):

```bash
dpkg -i vrouter-agent_<version>_amd64.deb
```

Edit `/etc/default/vrouter-agent`:

```bash
AGENT_ARGS="--server 172.30.0.40:30051"   # NodePort address
VRF_NAME=mgmt                              # optional: run inside a VRF
```

```bash
systemctl start vrouter-agent
systemctl status vrouter-agent
```

### Getting the agentID

By default `vrouter-agent` uses `/etc/machine-id` as its agent ID:

```bash
cat /etc/machine-id
# e.g. 7dea4734a47e49b0952457b684587e7c
```

You can override it with `--agent-id` or the `AGENT_ID` environment variable in `/etc/default/vrouter-agent`.

### VRouterTarget configuration

```yaml
apiVersion: vrouter.kojuro.date/v1
kind: VRouterTarget
metadata:
  name: router-daemon
  namespace: default
spec:
  provider:
    type: vrouter-daemon
    daemon:
      address: "vrouter-daemon.vrouter-system.svc:50052"  # ClusterIP service
      agentID: "7dea4734a47e49b0952457b684587e7c"         # /etc/machine-id on router host
      timeoutSeconds: 60                                   # optional, default 60
  params:
    hostname: "my-router"
```

### VM running detection

`IsVMRunning` calls `ControlService.IsConnected`. If the agent is not connected to the daemon (VM stopped, agent not running, or network issue), the VM is treated as stopped and config apply is skipped until the agent reconnects.

### Disconnect policy

The agent supports a `--disconnect-policy` flag that controls behavior when the server is unreachable:

| Policy | Behavior |
|--------|----------|
| `keep` (default) | Maintain current config |
| `rollback` | Re-apply init config after repeated failures |

### Comparison with other providers

| | KubeVirt | Proxmox VE | vrouter-daemon |
|---|---|---|---|
| Config delivery | QGA via WebSocket pod exec | QGA via REST API | gRPC (daemon) |
| Script rendering | Operator-side | Operator-side | Daemon-side |
| VM running detect | VMI object + watch | Proxmox API | `IsConnected` RPC |
| Bare metal support | No | No | Yes |
| Extra infra needed | KubeVirt | Proxmox VE | vrouter-daemon + Redis |

---

## VRouterTarget Status

The `VRouterTarget` controller polls `IsVMRunning` every 60 seconds and updates `status.vmRunning`. For KubeVirt in the operator's own cluster, VMI watch events trigger an immediate check without waiting for the next poll. A KubeVirt VM in a remote cluster (`kubevirt.kubeconfig`) relies on the 60-second poll.

| Field | Description |
|-------|-------------|
| `status.vmRunning` | Whether the VM was observed as running in the last poll |
| `status.proxmoxNode` | Proxmox node hosting the VM (Proxmox provider only) |
| `status.lastRebootTime` | Start of the last detected reboot (Proxmox, and KubeVirt in a remote cluster) |
| `status.bootID` | Guest boot ID read at the last successful poll (KubeVirt in a remote cluster only; experimental) |

When `vmRunning` changes from `false` to `true`, all referencing `VRouterConfig` resources are automatically re-enqueued for reconcile.

```bash
kubectl get vrt                  # shows VM Running column
kubectl get vrt router-kubevirt -o jsonpath='{.status.vmRunning}'
```

---

## Direct VRouterConfig (without Binding)

For simple cases or direct management, create a `VRouterConfig` directly:

```yaml
apiVersion: vrouter.kojuro.date/v1
kind: VRouterConfig
metadata:
  name: my-router-config
  namespace: default
spec:
  targetRef:
    name: router-kubevirt
  save: true
  commands: |
    set system host-name 'my-router'
```

---

## Params Merge

A `VRouterBinding` can also list `paramsRefs` — an ordered list of `VRouterParams` objects — alongside its own `params`, and its `VRouterTarget` can have `params` too. All three are merged with **target params taking priority**, then binding params, then paramsRefs (later entries in the list override earlier ones):

```
final params = paramsRefs (in list order) ← binding.params ← target.params
```

---

## Validation

The validating webhook enforces rules that the CRD schema alone can't express — see [docs/SPEC.md §6.2](docs/SPEC.md) for the full list. The most common ones you'll hit:

- Every `templateRef`/`templateRefs`/`paramsRefs`/`targetRefs`/`clusterRef` must point to an object that exists **in the same namespace** as the object referencing it — cross-namespace references are rejected.
- A `VRouterTarget` cannot be deleted while any `VRouterBinding` or `VRouterConfig` in the same namespace still references it; a `VRouterParams` cannot be deleted while any `VRouterBinding` in the same namespace still references it via `paramsRefs`.
- `VRouterTemplate.spec.config`/`commands` must parse as valid `text/template` syntax at admission time, not just at render time.

Webhooks require cert-manager for TLS (see [Installation](#installation)). The `ENABLE_WEBHOOKS=false` environment variable is only for a local run of the manager outside a cluster (`ENABLE_WEBHOOKS=false go run ./cmd/main.go`, see [Development](#development)); it turns off all of the above validation. Do not set it in a cluster install: the Helm chart and the manifests always install the webhook configurations with `failurePolicy: Fail`, so with the webhook server off the API server rejects every create and update of the six custom resources, the writes of the operator itself included.

---

## VRouterConfig Status

| Phase | Meaning |
|-------|---------|
| `Pending` | Waiting for VM to be ready, or not applied because an older `VRouterConfig` uses the same target (reason `TargetConflict`), the `VRouterTarget` does not exist (reason `TargetNotFound`; applied when it is created), `targetRef` or the target's `clusterRef` names another namespace (reason `UnresolvedReference`; fix the reference), another config of the target ran on the router and this one is applied again (reason `ReapplyRequested`), or the VM of a local KubeVirt target stopped after an apply (reason `VMNotRunning`; applied again when it runs) |
| `Applying` | Script dispatched, waiting for completion |
| `Applied` | Config applied successfully |
| `Failed` | Script exited with non-zero code, was killed by a signal, is too large for the provider, or lost its result on three dispatches (reason `ResultLost`) (no auto-retry; edit spec to retry. A second VRouterConfig of the same target that had run there and then stops can trigger one more apply) |

The `Applied` condition is set for `kubectl wait` support:

```bash
kubectl wait vrc/<name> --for=condition=Applied --timeout=120s
```

The size of `config` plus `commands` is limited: about 255 KiB on KubeVirt and Proxmox VE (the rendered apply script must stay within 256 KiB), and about 4 MiB on vrouter-daemon. A larger config fails at once with `Applied=False`, reason `ConfigTooLarge`. The limit comes from the commit time of the router: in CI a configuration of 200 KB took about 2.5 minutes to commit and one of 500 KB passed the apply timeout of 5 minutes. See `docs/SPEC.md` §7.5 and [issue #70](https://github.com/tjjh89017/vrouter-operator/issues/70).

How the script reaches the router:

- **KubeVirt** sends every script gzip-compressed in as many guest agent calls as it needs, and a start command in the guest runs it only after its sha256 matches. The guest needs `sh`, `cat`, `gzip`, `sha256sum` and `rm` (GNU coreutils or busybox). A remote KubeVirt cluster gets writes of 4 KiB, so that a request line stays below 7 KiB for a reverse proxy with the nginx default of 8 KiB; that bound is computed, not observed through a real proxy.
- **Proxmox VE** sends a script of up to 61440 characters (about 59.3 KiB of config) in one `agent/file-write`, unchanged from earlier releases. Only a larger script goes compressed in parts, with the same start command and the same tools in the guest. The part transfer has not been run on a real Proxmox VE host.
- If the start command cannot rebuild the script, or the rebuilt script does not match its sha256, the script does not run, and the config fails with `Applied=False`, reason `TransferFailed`; the message names the case and the error of the tool. It is not retried.

---

## Guest OS Support

| Guest OS | `/etc/os-release` ID | Router service unit | Notes |
|----------|---------------------|---------------------|-------|
| [VyOS](https://vyos.io/) | `vyos` | `vyos-router.service` | Validated on Harvester and Proxmox VE |
| [DozenOS](https://dozenos.github.io/dozenos-nightly-build/) | `dozenos` | `dozenos-router.service` | Community 1:1 rebuild of VyOS rolling with freely downloadable nightly images; used by the CI e2e suite |

The KubeVirt and Proxmox VE providers auto-detect the guest flavor by reading `/etc/os-release` over QGA and resolve the router service unit from its `ID` field; on KubeVirt an unknown ID fails loudly instead of guessing. The detection on Proxmox VE has not been run against a real Proxmox VE host, so on Proxmox VE a guest whose `/etc/os-release` gives no supported `ID` (unknown ID, no `ID` line, missing file) is checked with `vyos-router.service`, as before the detection; when that check fails, the reason says that the flavor was not detected. An error of the guest agent itself is still an error. Both flavors share the same vbash/commit semantics, so templates and bindings work unchanged on either.

---

## Provider Support

| Provider | Status | Notes |
|----------|--------|-------|
| KubeVirt | ✅ Supported | Same-cluster KubeVirt is the main supported setup. Remote KubeVirt is experimental and can change (kubeconfig Secret, remote Kubernetes 1.30+; restart detection by a 60s boot ID poll); pod exec into virt-launcher pod |
| Proxmox VE | ✅ Supported | REST API + QGA; credentials via ProxmoxCluster |
| vrouter-daemon (gRPC) | ✅ Supported | Standalone daemon; bare metal or any VM |

---

## Documentation

| Document | Description |
|----------|-------------|
| [docs/SPEC.md](docs/SPEC.md) | Authoritative design spec (implemented state) |
| [docs/TODO.md](docs/TODO.md) | Backlog — planned features, not yet implemented |
| [docs/proposals/](docs/proposals/) | Design proposals for future features |

---

## Development

```bash
# Build
make build

# Run locally (webhooks disabled)
ENABLE_WEBHOOKS=false go run ./cmd/main.go

# Run tests
make test

# Lint / format
make fmt
make vet
make lint

# After modifying api/v1/ types or kubebuilder markers
make generate   # regenerate zz_generated.deepcopy.go
make manifests  # regenerate CRDs and RBAC
```

See [docs/SPEC.md](docs/SPEC.md) for the full design (controller reconcile flows, provider interface, params merge semantics, template engine, and webhook validation rules).

> All commits require DCO sign-off: `git commit -s`
