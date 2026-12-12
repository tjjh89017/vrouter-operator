# vRouter-Operator

A Kubernetes Operator that manages the virtual router configuration running on KubeVirt, Proxmox VE, or bare-metal via the vrouter-daemon gRPC agent. On KubeVirt and Proxmox VE the configuration is delivered via QEMU Guest Agent (QGA) over a virtio channel: no network path to the router and no sidecar injection are needed. The vrouter-daemon provider instead uses a gRPC agent on the router that connects to a server in the cluster.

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

- Kubernetes cluster, version 1.30 or later (the Helm chart sets `kubeVersion: ">=1.30.0-0"`). The `kubevirt` provider runs commands in the guest only through the WebSocket pod exec protocol (`v5.channel.k8s.io`), which the API server serves by default from 1.30. The same minimum applies to a remote KubeVirt cluster. The operator needs `get` and `create` on `pods/exec`. CI runs the end-to-end tests on k3s 1.35 with KubeVirt 1.9; the versions 1.30 to 1.34 are not tested.
  - KubeVirt installed for the `kubevirt` provider, in the operator's cluster or (experimental) in a remote cluster reached through a kubeconfig Secret. The operator also starts on a cluster without KubeVirt; it then turns off its local VMI watch, so restart it after you install KubeVirt there
  - Proxmox VE cluster accessible for the `proxmox` provider
  - [vrouter-daemon](https://github.com/tjjh89017/vrouter-daemon) deployed for the `vrouter-daemon` provider
- cert-manager (for webhook TLS)
- A router image that has the commands of [Guest requirements](#guest-requirements).

### Guest requirements

The `kubevirt` and `proxmox` providers deliver the configuration over QGA and run these programs in the guest (no `cloud-init` needed). See [docs/SPEC.md §7.4-7.5](docs/SPEC.md) for exactly how config is applied inside the guest.

| Step | Programs in the guest | KubeVirt | Proxmox VE |
|------|-----------------------|----------|------------|
| Guest agent | `qemu-guest-agent` with `guest-ping`, `guest-exec`, `guest-exec-status`, and on KubeVirt `guest-file-open`, `guest-file-write`, `guest-file-close` | yes | yes (through `agent/file-write`) |
| Readiness check | `/bin/cat /etc/os-release`, `/usr/bin/systemctl show` of the router unit of the flavor (`vyos-router.service`, `dozenos-router.service`) | yes | yes |
| Start of a script sent in parts | `/bin/sh`, `cat`, `gzip`, `sha256sum`, `rm` (GNU coreutils or busybox) | every script | a script that one `agent/file-write` does not carry (more than 61440 characters, or a request body over 64 KiB) |
| Start of a script sent in one call | `/bin/vbash` | no | a script that fits in one `agent/file-write` |
| Apply script | `/bin/vbash`, `id`, `flock` (util-linux, with `-o` and `-E`), `sg`, `readlink`, `rm`, `find` (with `-mmin` and `-delete`), `/opt/vyatta/etc/functions/script-template` | yes | yes |
| Removal after a failed start | `/bin/rm` | yes | yes |
| Reboot detection | `/bin/cat /proc/sys/kernel/random/boot_id /proc/uptime` (remote KubeVirt only, experimental) | remote only | `cat /proc/uptime` with `checkGuestUptime: true` |

A missing `flock` or `sg` makes the apply script exit non-zero before it loads anything (reason `ConfigFailed`); without `find`, stale script files are not removed; a missing `cat`, `gzip`, `sha256sum` or `rm` in the start makes the config fail with reason `TransferFailed`. A missing `/bin/sh` (start in parts) or `/bin/vbash` (start in one call) makes the guest agent refuse the exec itself: the config stays in its phase with no new reason, the operator log shows the reconcile error `exec script: ...`, and the dispatch is tried again with the backoff of the manager. The `vrouter-daemon` provider runs no program in the guest itself: the vrouter-daemon agent renders and runs the apply script (see [vrouter-daemon Provider](#vrouter-daemon-provider)).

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

`./charts/vrouter-operator` is the chart in a checkout of this repository. Each GitHub release also carries the packaged chart (`vrouter-operator-<chart version>.tgz`) and `install.yaml`; `helm install vrouter-operator vrouter-operator-<chart version>.tgz ...` installs the packaged chart the same way.

The chart has these values: `controllerManager.manager.image.repository`, `controllerManager.manager.image.tag` (empty: the `appVersion` of the chart), `controllerManager.manager.imagePullPolicy`, `controllerManager.manager.args`, `controllerManager.manager.env` (extra environment variables of the manager), `controllerManager.manager.resources`, `controllerManager.manager.containerSecurityContext`, `controllerManager.replicas`, `controllerManager.nodeSelector`, `controllerManager.tolerations`, `controllerManager.topologySpreadConstraints`, `controllerManager.podSecurityContext`, `imagePullSecrets`, `serviceAccount`, `metricsService`, `webhookService` and `kubernetesClusterDomain`. There is no value that turns the webhooks off (see [Validation](#validation)).

#### Common values overrides

```bash
# Pin to a specific image tag
helm install vrouter-operator ./charts/vrouter-operator \
  --namespace vrouter-system --create-namespace \
  --set controllerManager.manager.image.tag=1.4.0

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

After an upgrade from chart 0.3.2 (release 1.3.2), the Secret `metrics-server-cert` of its unused metrics Certificate stays in the release namespace; see [Upgrading from 1.3](#upgrading-from-13). Delete it too:

```bash
kubectl delete secret metrics-server-cert --namespace vrouter-system --ignore-not-found
```

### Kustomize / raw manifests

These commands act on the cluster of your current kubeconfig context.

```bash
make install          # install CRDs into current cluster
make deploy           # deploys ghcr.io/tjjh89017/vrouter-operator:latest by default
# or pin a version:
make deploy IMG=ghcr.io/tjjh89017/vrouter-operator:1.4.0
```

### Single YAML

```bash
make build-installer IMG=ghcr.io/tjjh89017/vrouter-operator:1.4.0   # writes dist/install.yaml
kubectl apply -f dist/install.yaml
```

Or apply the `install.yaml` of a GitHub release. The kustomize manifests and `install.yaml` need cert-manager too; they create the same webhook configurations with `failurePolicy: Fail` and one cert-manager Certificate, for the webhook. Their CRDs carry no `helm.sh/resource-policy: keep`: `make undeploy` or `kubectl delete -f dist/install.yaml` deletes the CRDs and with them every custom resource, so delete the custom resources first, as in step 1 of the Helm uninstall above. For an upgrade from the 1.3.2 manifests, see [Upgrading from 1.3](#upgrading-from-13).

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

Without `kubevirt.kubeconfig` the VM is in the operator's own cluster, and `kubevirt.namespace` must be empty or equal to the VRouterTarget's own namespace: the webhook rejects any other namespace, and the controllers do not use such a target (its VRouterTarget shows `Ready=False` and its VRouterConfigs `Applied=False`, both with reason `UnresolvedReference`). An empty `kubevirt.namespace` means the VRouterTarget's own namespace.

> **Experimental.** KubeVirt in the same cluster as the operator is the main supported setup. Managing VMs in a remote KubeVirt cluster through `kubevirt.kubeconfig` is an experimental feature: the field and its behavior, including the restart detection below, can change in a later release without a deprecation period.
>
> **Restart of a remote VM.** No VMI event reaches the operator from a remote cluster, so the `VRouterTarget` controller polls. On each 60-second poll of a running remote VM it reads the guest boot ID (`/proc/sys/kernel/random/boot_id`) with one guest call, and records it in `status.bootID`. When the ID changes, it sets `status.lastRebootTime`, and the active `VRouterConfig` of the target is applied once again, unless it already applied in the new boot. A config that a target conflict blocks is not applied. This matters for `save: false`, where the router boots with its saved configuration. The delay is up to one poll interval after the guest agent answers again. The first boot ID that a target records (a new target, or the first poll after an upgrade) causes no apply, unless a config of the target was dispatched by this operator version before that boot started: then the guest restarted before the first successful read, and the config applies once again. The in-cluster KubeVirt path does not read the boot ID, because it watches the VMIs. Not covered: a guest without `/bin/cat` or the boot ID file (detection stays off), several restarts between two polls count as one, and a restart between the last poll of an older operator version and the first poll after the upgrade is not detected.
>
> **Upgrade the CRDs with the operator.** An operator of this version with older CRDs loses `status.bootID` on every write, because the API server drops the unknown field. Every poll is then a first boot ID, and detection falls back to comparing the dispatch time of the configs with the boot time computed on that poll: a restart after a dispatch still sets `status.lastRebootTime` and applies the config once. This is less exact. A long pause of the VM, a leader change to a node whose clock is ahead, or a slow read can each move the computed boot time past a dispatch and cause one extra apply, which loads the same full configuration again.
>
> **Scale of the remote poll.** These are estimates, not measurements. Before this change, a poll of a running remote target made one VMI Get. Now it makes a VMI Get, a virt-launcher Pod List and two pod execs, about 0.3 to 1 second. A guest agent that does not answer costs up to 10 seconds, the bound of the boot ID read. The `VRouterTarget` controller has one worker for all targets: local, remote and Proxmox. With about 60 to 120 running remote targets, or about 6 guests that do not answer, one round of polls takes longer than 60 seconds. The poll period of every target then grows to the length of the round. Restart detection of remote targets is late by that time, and `vmRunning` of local and Proxmox targets is updated late. The queue does not grow, because it holds each target once.

**KubeVirt in another cluster (experimental):** set `kubevirt.kubeconfig.secretRef` to a Secret in the VRouterTarget's namespace that holds a kubeconfig for the remote cluster. `kubevirt.namespace` then names a namespace in the remote cluster. The operator uses the kubeconfig's `current-context` and accepts inline credentials only (`token`, `client-certificate-data`, `client-key-data`, `certificate-authority-data`); `exec`, `auth-provider` and file-path fields are rejected. The remote identity needs `get` on `virtualmachineinstances`, `list` on `pods` and `get` plus `create` on `pods/exec` in the VM's namespace. Like the local cluster, the remote cluster must run Kubernetes 1.30 or later (see Prerequisites). See [docs/SPEC.md §9.6](docs/SPEC.md) and §8.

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

`clusterRef.namespace` must be empty or equal to the VRouterTarget's own namespace (see [Validation](#validation)).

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

The operator will automatically create a `VRouterConfig` named `<binding>.<target>` for each target and apply it to the VM via QGA or gRPC. The binding name and each target name are written as label values of that VRouterConfig, so each must be at most 63 characters; the webhook rejects a longer name.

A binding writes and deletes only the VRouterConfigs that it controls (their controller owner reference names the binding). If a VRouterConfig with the generated name already exists and another object, or no object, controls it, the binding does not change it and shows `Ready=False` with reason `ConfigNotControlled`; the message says what to do (delete that VRouterConfig, or set its controller owner reference to the binding). A VRouterConfig of an earlier binding of the same name, which is gone, is taken over without an apply.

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

## Upgrading from 1.3

Upgrade the CRDs together with the operator (the Helm chart does this). Check these changes before you upgrade; [docs/SPEC.md §6.2 "Upgrade from v1.3.2"](docs/SPEC.md#upgrade-from-v132) has the details.

- **Kubernetes 1.30 or later.** The KubeVirt provider uses only the WebSocket pod exec protocol, and the chart refuses an older cluster. The operator role now needs `get` and `create` on `pods/exec` (the chart and the manifests carry it); give a remote KubeVirt identity (experimental) the same.
- **Guest tools.** The apply script now also needs `flock` (util-linux), `find` and `rm`, next to `sg`, `readlink` and `id` as before, and the start of a script sent in parts needs `sh`, `cat`, `gzip`, `sha256sum` and `rm` (see [Guest requirements](#guest-requirements)). Every KubeVirt script is sent in parts.
- **Script files.** Each dispatch writes its own script file `/root/vrouter-apply-<random>.sh` instead of `/tmp/vrouter-apply.sh`; a script run removes the old file once it is 60 minutes old. Two apply runs on one router no longer overlap: the second waits (`Pending`, reason `ApplyBusy`) and is dispatched again.
- **Proxmox VE readiness.** The readiness check reads `/etc/os-release` to pick the router service unit; a guest without a supported `ID` is checked with `vyos-router.service`, as in 1.3.
- **One VRouterConfig per target.** Only the oldest VRouterConfig of a target is applied; the others stay `Pending` with reason `TargetConflict`.
- **References to another namespace.** The controllers refuse them also for objects that exist from before (reason `UnresolvedReference`), and an in-cluster KubeVirt target whose `kubevirt.namespace` names another namespace stops working at once. Move such objects into one namespace.
- **Template functions.** The key, certificate, password hash and AES functions are removed, and some functions are bounded (see [Templates](#templates)). A binding whose template uses one fails to render.
- **VRouterConfigs that a binding does not control.** A binding no longer writes over or deletes a VRouterConfig that it does not control; it reports `ConfigNotControlled`. Configs that a binding generated keep working, except after `kubectl delete vrouterbinding --cascade=orphan`. Delete any hand-made VRouterConfig that has the name `<binding>.<target>` of an existing binding.
- **Webhook rules.** A `WaitForApplied` rollout with `pollInterval: 0s` is rejected at the next create or update. A name of more than 63 characters is rejected only on the create of a VRouterTarget or VRouterBinding, and in a `targetRefs` entry that a binding create or update adds. An existing object with such a name stays accepted, but its binding cannot write the VRouterConfig, because the name is a label value of it: the API server rejects the write, and in the default rollout mode the binding shows `Ready=False`, reason `ReconcileError`, with that error (in a `FixedInterval` or `WaitForApplied` rollout the error is only in the operator log). Rename such objects that a binding uses; 1.3 could not write those configs either.
- **New results.** A configuration over the size limit fails with `ConfigTooLarge`; when the result is lost on 3 dispatches in total for one generation, the config fails with `ResultLost`; a failed start of a script sent in parts fails with `TransferFailed`. An endpoint that does not answer gives `Pending` with `EndpointUnreachable` instead of reconcile errors. The VM stop of an in-cluster KubeVirt target sets an `Applied` config back to `Pending` (`VMNotRunning`), and it is applied again when the VM runs.
- **vrouter-daemon.** `save: false` has no effect (the webhook warns); a config with a line `VYOS_CONFIG_EOF` fails with `ApplyRejected`; an apply with no confirmed result is dispatched at most 3 times in total for one generation, then fails with `ApplyUnconfirmed`.
- **Helm chart.** The CRDs are kept on `helm uninstall`. `helm upgrade` deletes the unused Certificate `<release>-metrics-certs` of chart 0.3.2, but its Secret `metrics-server-cert` stays in the release namespace; delete it by hand.
- **Kustomize or `install.yaml`.** The 1.3.2 manifests also had the unused Certificate `vrouter-operator-metrics-certs` in `vrouter-operator-system`. `kubectl apply` of the new file does not remove it; delete it and its Secret by hand:
  ```bash
  kubectl delete certificate vrouter-operator-metrics-certs --namespace vrouter-operator-system --ignore-not-found
  kubectl delete secret metrics-server-cert --namespace vrouter-operator-system --ignore-not-found
  ```

---

## Proxmox Provider

The Proxmox provider uses the Proxmox REST API to communicate with VMs via QEMU Guest Agent.

### ProxmoxCluster

`ProxmoxCluster` centralises endpoint and credential configuration for a Proxmox VE cluster. All `VRouterTarget` resources on the same cluster share one `ProxmoxCluster` instead of repeating credentials per target.

The controller polls `/cluster/resources` on `syncInterval` and writes the resolved node name into `VRouterTarget.status.proxmoxNode`, eliminating per-operation node-lookup API calls.

The endpoints are tried in order. A request that cannot reach an endpoint goes to the next one. For the requests of a VRouterTarget or a VRouterConfig, an HTTP answer of an endpoint, an error answer too, is the result. The read-only requests of the ProxmoxCluster sync (the VM list and the guest uptime read) also try the next endpoint after an error answer. A request that may change the guest (a file write, the start of the apply script) goes to the next endpoint only when it got no connection, so a guest command never runs twice.

If the poll of `/cluster/resources` fails, the controller sets `Synced=False` and marks the VMs of the cluster as stopped (`status.vmRunning=false`); it polls again after `syncInterval`. While every endpoint is held as not answering (see [Check status](#5-check-status)), a sync sends no request and leaves `vmRunning` as it is.

The Proxmox provider has no end-to-end test in CI, and the current code has not run against a real Proxmox VE host. Unit tests cover its API requests against a fake server.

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
| Proxmox stop → start (hard restart) | Proxmox uptime resets → detected when a sync sees an uptime of at most 1.5 × `syncInterval` |
| Guest `reboot` command (soft reboot) | Detected via `checkGuestUptime: true` (default); reads `/proc/uptime` via QGA, same uptime rule |

For KubeVirt in a remote cluster (experimental), see the restart detection note in the KubeVirt section.

When a reboot is detected, `VRouterTarget.status.lastRebootTime` is updated and the `VRouterConfig` controller applies the active VRouterConfig of the target once more, also a `Failed` one. One reboot forces at most one apply, also when that apply fails. A sync that comes late, so that the uptime has passed 1.5 × `syncInterval`, misses the reboot.

### Check sync status

```bash
kubectl wait --for=condition=Synced proxmoxcluster/pve-cluster --timeout=120s
kubectl get vrt router-proxmox -o jsonpath='{.status.proxmoxNode}'
```

---

## vrouter-daemon Provider

The `vrouter-daemon` provider enables managing virtual routers on **bare metal or any VM** without KubeVirt or Proxmox VE. It uses the [vrouter-daemon](https://github.com/tjjh89017/vrouter-daemon) gRPC agent, which runs on the router host and connects back to a server deployed in Kubernetes. The facts about vrouter-daemon below are those of its release v0.1.0.

The vrouter-daemon provider has no end-to-end test in CI, and the current operator code has not run against a real vrouter-daemon. Unit tests cover it against a fake gRPC server.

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

From a checkout of the vrouter-daemon repository:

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
| `rollback` | Re-apply the init config (`--init-config`) after `--init-max-retries` (default 3) consecutive connection failures |

### Behaviour of the operator with vrouter-daemon

- The agent renders and runs the apply script. It always saves the configuration, so `save: false` has no effect; the webhook warns about it.
- The agent writes `config` into a here-document with the fixed delimiter `VYOS_CONFIG_EOF`. The operator sends no config that has a line equal to `VYOS_CONFIG_EOF`: such a config fails with reason `ApplyRejected`.
- A failure of the daemon or of its connection to the agent makes the config wait (`Pending`, reason `DaemonUnavailable`) and dispatches it again every 30 seconds, without an end. An outcome that does not tell whether the agent applied the configuration (reason `ApplyUnconfirmed`) is dispatched again, at most 3 dispatches in total for one generation; after the third the config is `Failed`. The count is kept in memory and starts again after a restart of the operator.
- The size limit of `config` plus `commands` is about 4 MiB (the default gRPC message limit), but the VRouterConfig object itself must fit in the request limit of the API server first (see [Limits](#limits)).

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
| `status.conditions` | `Ready=False`, reason `UnresolvedReference`, while the controllers do not use the target: its `proxmox.clusterRef` names another namespace, or it is an in-cluster KubeVirt target whose `kubevirt.namespace` names another namespace. Such a target is not polled, and its VRouterConfigs are not applied. Fix the reference; the condition then goes away. A target in use has no `Ready` condition |

Every status write of a VRouterTarget, such as a change of `vmRunning`, queues the VRouterConfigs that reference it. `status.vmRunning` is for display, and the VRouterConfig controller asks the provider itself. A failed poll of the VRouterTarget controller leaves the last value; a failed sync of a ProxmoxCluster sets `vmRunning` to `false` on the Proxmox targets of that cluster.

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

A key that a later layer sets overrides the earlier value even when the later value is `false`, `""` or `0`; leave the key out to keep the earlier value. Maps merge key by key; a list replaces the earlier list, an empty list too (see [docs/SPEC.md §4.3](docs/SPEC.md)).

---

## Templates

Templates use Go `text/template` with the [sprig](https://masterminds.github.io/sprig/) v3 functions, with these changes (see [docs/SPEC.md §5](docs/SPEC.md)):

- Removed: `env`, `expandenv`, `getHostByName`, `genPrivateKey`, `genCA`, `genCAWithKey`, `genSelfSignedCert`, `genSelfSignedCertWithKey`, `genSignedCert`, `genSignedCertWithKey`, `buildCustomCert`, `bcrypt`, `htpasswd`, `derivePassword`, `encryptAES`, `decryptAES`. A template that calls one is rejected at admission, and an existing one fails to render. Put keys, certificates and password hashes into `params`.
- Bounded: `repeat`, `indent`, `nindent` and the random string functions fail for a result over 1 MiB; `until`, `untilStep` and `seq` fail for more than 65536 elements.
- `required` and `toYaml` are Helm functions, not sprig functions, and are not available.
- `now`, the date functions of `now`, the random functions, `shuffle` and `uuidv4` give a new value at every render, so the router applies the configuration again at every reconcile of the binding. Pass such a value through `params` instead.

---

## Validation

The validating webhook enforces rules that the CRD schema alone can't express — see [docs/SPEC.md §6.2](docs/SPEC.md) for the full list. The most common ones you'll hit:

- Every `templateRef`/`templateRefs`/`paramsRefs`/`targetRefs`/`targetRef`/`clusterRef` must name an object **in the same namespace** as the object referencing it — cross-namespace references are rejected. The webhook also checks that the objects of a binding and the target of a VRouterConfig exist; it does not check that the ProxmoxCluster of a `clusterRef` exists. The controllers refuse a reference to another namespace too, also when the webhooks are off or the object is older than the rule (reason `UnresolvedReference`).
- An in-cluster KubeVirt target (no `kubevirt.kubeconfig`) must have an empty `kubevirt.namespace` or its own namespace.
- A new `VRouterTarget` or `VRouterBinding`, and each `targetRefs` entry that a create or update adds, must have a name of at most 63 characters.
- A `WaitForApplied` rollout needs a `pollInterval` greater than 0s, and a `FixedInterval` rollout a `waitInterval` greater than 0s.
- A `VRouterTarget` cannot be deleted while any `VRouterBinding` or `VRouterConfig` in the same namespace still references it; a `VRouterParams` cannot be deleted while any `VRouterBinding` in the same namespace still references it via `paramsRefs`.
- `VRouterTemplate.spec.config`/`commands` must parse as valid `text/template` syntax at admission time, not just at render time, and call no removed function.
- Warnings, not rejections: a second VRouterConfig for a target (only the oldest is applied), and `save: false` for a `vrouter-daemon` target.

Webhooks require cert-manager for TLS (see [Installation](#installation)). The `ENABLE_WEBHOOKS=false` environment variable is only for a local run of the manager outside a cluster (`ENABLE_WEBHOOKS=false go run ./cmd/main.go`, see [Development](#development)); it turns off all of the above validation. Do not set it in a cluster install: the Helm chart and the manifests always install the webhook configurations with `failurePolicy: Fail`, and the chart has no value to remove them, so with the webhook server off the API server rejects every create and update of the six custom resources, the writes of the operator itself included.

---

## VRouterConfig Status

`kubectl get vrc` shows the phase and, in the `Reason` column, the reason of the `Applied` condition. `status.message` has the details. The `Applied` condition is set for `kubectl wait` support; its `observedGeneration` is the generation of the spec that the result belongs to.

```bash
kubectl wait vrc/<name> --for=condition=Applied --timeout=120s
```

| Phase | Reason | Meaning | What to do |
|-------|--------|---------|------------|
| `Pending` | (none) | Not dispatched yet: the VM is not running, or the router is not ready (the readiness check runs again every 10 s). The status does not say which; the operator log has the line `router not ready, will retry` with the cause | Start the VM; check the guest agent and the router service unit |
| `Pending` | `TargetConflict` | An older VRouterConfig uses the same target; only the oldest one is applied | Delete one of the two, or remove the target from one binding. The waiting config is applied by itself when the older one goes |
| `Pending` | `TargetNotFound` | The VRouterTarget does not exist | Create it; the config is applied then |
| `Pending` | `UnresolvedReference` | `targetRef` or the target's `clusterRef` names another namespace, or the target is an in-cluster KubeVirt target of another namespace | Fix the reference |
| `Pending` | `RouterNotReady` | The config was applied, and then the readiness check failed (for example during a reboot) | Nothing; it is applied again when the router is ready |
| `Pending` | `VMNotRunning` | The VM of an in-cluster KubeVirt target stopped after the apply | Start the VM; the config is applied again |
| `Pending` | `ReapplyRequested` | A younger VRouterConfig of the target ran on the router, so this one is applied again | Nothing |
| `Pending` | `ApplyBusy` | Another apply run holds the lock on the router; dispatched again every 3 s | Nothing. If it lasts, look for a hung apply on the router; `ApplyDeferred` shows since when |
| `Pending` | `EndpointUnreachable` | The Proxmox API, the remote API server (experimental) or the vrouter-daemon address does not answer | Fix the endpoint; the config continues by itself (see [Check status](#5-check-status)) |
| `Pending` | `DaemonUnavailable` | vrouter-daemon or its connection to the agent failed; dispatched again every 30 s | Check vrouter-daemon and the agent |
| `Pending` | `ApplyUnconfirmed` | vrouter-daemon gave no confirmed result; dispatched again after 30 s, at most 3 dispatches in total per generation (the count is in memory and starts again after an operator restart) | Check the router |
| `Pending` | `Applying` | The result of the last dispatch was lost (message `previous apply result was lost; re-applying`); the `Applied` condition keeps the reason of that dispatch. Dispatched again after 3 s | Nothing. After 3 lost results in total for one generation the config is `Failed`, reason `ResultLost` |
| `Applying` | `Applying` | Script dispatched, waiting for its result (at most 5 minutes) | Wait |
| `Applied` | `ConfigApplied` | Config applied successfully | |
| `Failed` | `ConfigFailed` | The script exited non-zero, was killed by a signal, or printed `Set failed`, `Commit failed` or `Delete failed` | Fix the configuration |
| `Failed` | `ApplyTimeout` | No result within 5 minutes | Check the router; the script may still run there |
| `Failed` | `ConfigTooLarge` | `config` plus `commands` passes the size limit (see [Limits](#limits)) | Make the configuration smaller |
| `Failed` | `TransferFailed` | The start command could not rebuild the script from its parts, or its sha256 did not match; the script did not run | Check the tools of [Guest requirements](#guest-requirements) and the free space in `/root` |
| `Failed` | `ResultLost` | The result of the apply was lost on 3 dispatches in total of one generation (the guest agent forgot the process, for example after it restarted). The count is in memory: an operator restart, and a reboot that the target records, start it again. The router may have applied the configuration | Check the router. On a remote KubeVirt target, keep the output of `commands` small (see [Limits](#limits)) |
| `Failed` | `ApplyRejected` | vrouter-daemon refused the request, or the config has a line `VYOS_CONFIG_EOF` | Fix the request or the configuration |
| `Failed` | `ApplyUnconfirmed` | Three dispatches of vrouter-daemon gave no confirmed result. The router may have applied the configuration | Check the router |

`ApplyDeferred` is a second condition: `True` while dispatches are repeated (reasons `ApplyBusy`, `DaemonUnavailable`, `ApplyUnconfirmed`, `EndpointUnreachable`); its `lastTransitionTime` says since when.

**A `Failed` config is not retried by itself.** To apply it again:

- A VRouterConfig that you created: change its spec (`config`, `commands`, `save` or `targetRef`). A change of labels or annotations does not count.
- A VRouterConfig of a binding: change what it renders (the template, the params or the binding), or delete the VRouterConfig. The binding creates it again, and it is applied once.

A `Failed` config is also applied once more after a reboot that the operator detects (Proxmox VE, remote KubeVirt), and when a younger VRouterConfig of the same target that ran on the router stops because of the conflict.

---

## VRouterBinding Status

The `Ready` condition:

| Status | Reason | Meaning | What to do |
|--------|--------|---------|------------|
| `True` | `ReconcileSucceeded` | Mode `Disabled`: every VRouterConfig was written. `FixedInterval`: the staggered writes finished (no check of the apply). `WaitForApplied`: every VRouterConfig is `Applied` for its current generation | |
| `False` | `RolloutInProgress` | A rollout writes one target after the other; the message shows the progress, or names a VRouterConfig whose target cannot be used | Wait; fix the named target |
| `False` | `RolloutHalted` | `WaitForApplied`: a VRouterConfig of the binding is `Failed` or in target conflict, so no further target is written. `FixedInterval`: `waitInterval` is not greater than 0s, so nothing is written | Fix or retry the failed config, remove its target from `targetRefs`, or fix `waitInterval` |
| `False` | `TargetConflict` | A VRouterConfig of the binding is not applied because an older one uses the same target | See `TargetConflict` above |
| `False` | `UnresolvedReference` | A reference names another namespace or an object that does not exist; the binding writes and deletes nothing | Fix the reference or create the object |
| `False` | `ConfigNotControlled` | A VRouterConfig with a generated name exists and the binding does not control it | Follow the message: delete it, or set its controller owner reference to the binding |
| `False` | `ReconcileError` | A render or orphan cleanup failed (for example a template error or a render over the limits); retried with backoff | Fix the template or the params |

Rollout modes (`spec.rollout.mode`): `Disabled` (default) writes every VRouterConfig at once; `FixedInterval` writes one target, waits `waitInterval`, writes the next, whatever the result; `WaitForApplied` writes one target, waits until its config is `Applied` (polled every `pollInterval`, default 10s) plus `waitAfterApplied` (default 0s), and halts on a `Failed` config. See [docs/SPEC.md §7.1](docs/SPEC.md).

## ProxmoxCluster Status

The `Synced` condition: `True` with reason `SyncSucceeded` after a successful poll; `False` with reason `FetchFailed` (the poll failed, for example with an HTTP error answer), `EndpointUnreachable` (no endpoint answers; the message names the endpoint, since when and why), `CredentialsNotFound` (the Secret of `credentialsRef` cannot be read) or `InvalidCredentials` (the Secret lacks `api-token-id` or `api-token-secret`). `status.lastSyncTime` is the last successful poll.

---

## Limits

| Limit | Value | Result |
|-------|-------|--------|
| `config` plus `commands`, KubeVirt and Proxmox VE | the rendered apply script must stay within 256 KiB (about 255 KiB of configuration) | `Failed`, reason `ConfigTooLarge`, before any guest call |
| `config` plus `commands`, vrouter-daemon | 4 MiB − 1 KiB of JSON payload | `Failed`, reason `ConfigTooLarge` |
| One VRouterConfig object | the request limit of the API server (etcd: about 1.5 MiB by default); `kubectl apply` stores the object in an annotation of at most 256 KiB | the write fails; use `kubectl create`/`replace` or server-side apply for a large config |
| One template render | 1 MiB | the binding shows `Ready=False`, reason `ReconcileError` |
| All renders of one binding reconcile | 16 MiB | `Ready=False`, reason `ReconcileError`; nothing is written |
| Names of a VRouterTarget, a VRouterBinding and its `targetRefs` | 63 characters | rejected by the webhook |
| Output of the apply script on a remote KubeVirt target (experimental) | about 768 KiB of stdout plus stderr (the 1 MiB cap of a remote pod exec output, base64) | the result is lost; after 3 dispatches in total `Failed`, reason `ResultLost` |
| Apply time | 5 minutes from the start of the script | `Failed`, reason `ApplyTimeout` |
| Router text in a status | 2 KiB per text, 8 KiB per message | cut, with a `...(truncated, N bytes total)` marker |

The 256 KiB limit comes from the commit time of the router: in CI on a DozenOS guest with 2 vCPUs, one large section of 200 KB took 152 to 160 seconds to commit, and one of 500 KB took 303 to 353 seconds, past the apply timeout of 5 minutes. See `docs/SPEC.md` §7.5 and [issue #70](https://github.com/tjjh89017/vrouter-operator/issues/70).

How the script reaches the router:

- **KubeVirt** sends every script gzip-compressed in as many guest agent calls as it needs, and a start command in the guest runs it only after its sha256 matches. A remote KubeVirt cluster gets writes of 4 KiB, so that a request line stays below 7 KiB for a reverse proxy with the nginx default of 8 KiB; that bound is computed, not observed through a real proxy.
- **Proxmox VE** sends a script of up to 61440 characters in one `agent/file-write` call, uncompressed; with no commands and `save: true` that is a config of at most 60655 characters (about 59.2 KiB). The JSON request body must also stay within 64 KiB, so a config with many characters that JSON escapes (quotes, backslashes, control characters) goes in parts earlier. Only a larger script goes compressed in parts, with the same start command. Neither path has run on a real Proxmox VE host with the current code.
- If the start command cannot rebuild the script, or the rebuilt script does not match its sha256, the script does not run, and the config fails with `Applied=False`, reason `TransferFailed`; the message names the case and the error of the tool. It is not retried.

---

## Guest OS Support

| Guest OS | `/etc/os-release` ID | Router service unit | Notes |
|----------|---------------------|---------------------|-------|
| [VyOS](https://vyos.io/) | `vyos` | `vyos-router.service` | Validated on Harvester and Proxmox VE with earlier releases (not verified for the current code); CI does not test a VyOS image |
| [DozenOS](https://dozenos.github.io/dozenos-nightly-build/) | `dozenos` | `dozenos-router.service` | Community 1:1 rebuild of VyOS rolling with freely downloadable nightly images; used by the CI e2e suite |

The KubeVirt and Proxmox VE providers auto-detect the guest flavor by reading `/etc/os-release` over QGA and resolve the router service unit from its `ID` field; on KubeVirt an unknown ID fails loudly instead of guessing. The detection on Proxmox VE has not been run against a real Proxmox VE host, so on Proxmox VE a guest whose `/etc/os-release` gives no supported `ID` (unknown ID, no `ID` line, missing file) is checked with `vyos-router.service`, as before the detection; when that check fails, its error (in the operator log, and in the `RouterNotReady` message of a config that was applied) says that the flavor was not detected. An error of the guest agent itself is still an error. Both flavors share the same vbash/commit semantics, so templates and bindings work unchanged on either.

---

## Provider Support

| Provider | Status | Notes |
|----------|--------|-------|
| KubeVirt (same cluster) | ✅ Supported, tested | The main supported setup; CI runs it end to end on a DozenOS guest; pod exec into virt-launcher pod |
| KubeVirt (remote cluster) | Experimental | Can change without a deprecation period (kubeconfig Secret, remote Kubernetes 1.30+; restart detection by a 60s boot ID poll); CI runs a separate end-to-end suite for it |
| Proxmox VE | Supported, not tested end to end | REST API + QGA; credentials via ProxmoxCluster. No CI job has a Proxmox VE host, and the current code has not run against one |
| vrouter-daemon (gRPC) | Supported, not tested end to end | Standalone daemon; bare metal or any VM. No CI job runs vrouter-daemon, and the current code has not run against one |

---

## Documentation

| Document | Description |
|----------|-------------|
| [docs/SPEC.md](docs/SPEC.md) | Authoritative design spec (implemented state) |
| [docs/TODO.md](docs/TODO.md) | Backlog — planned features, not yet implemented |
| [docs/proposals/](docs/proposals/) | Design proposals; the gRPC agent proposal is implemented as the vrouter-daemon provider, the others are future work |

---

## Development

```bash
# Build
make build

# Run locally (webhooks disabled)
ENABLE_WEBHOOKS=false go run ./cmd/main.go

# Run tests (unit and envtest; the e2e packages test/e2e and test/e2e-external need clusters, see AGENTS.md)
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
