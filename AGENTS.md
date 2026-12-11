# AGENTS.md

This file provides guidance to coding agents when working with code in this repository.

## Commands

```bash
# Build
make build           # runs manifests + generate + fmt + vet + go build
go build ./...       # quick compile check without code generation

# Code generation (run after modifying api/v1/ types or kubebuilder markers)
make generate        # regenerates zz_generated.deepcopy.go
make manifests       # regenerates CRDs, RBAC, webhook manifests in config/

# Tests
make test            # unit tests via envtest (downloads K8s binaries on first run); leaves out the e2e packages
go test ./internal/controller/... -run TestFoo  # run a single test
# e2e suites need real clusters (CI provisions them): make test-e2e runs
# test/e2e, make test-e2e-external runs test/e2e-external

# Lint / format
make fmt             # go fmt
make vet             # go vet
make lint            # golangci-lint (downloads to bin/ on first run)

# Run locally (no webhook TLS)
ENABLE_WEBHOOKS=false go run ./cmd/main.go

# Install CRDs into current cluster
make install

# Deploy to cluster
make deploy IMG=<image>

# Release packaging — single YAML (dist/install.yaml)
make build-installer IMG=<image>

# Release packaging — Helm chart (regenerate after CRD/manifest changes)
# Requires: go install github.com/arttor/helmify/cmd/helmify@latest
# Chart lives in charts/vrouter-operator/; run helm lint before committing
# CAUTION: the chart carries manual fixes helmify does not generate. Templates
# are intentionally comment-free, so this list is the only record — re-apply
# and verify each item after regenerating:
#   - deployment.yaml, metrics-service.yaml, webhook-service.yaml: no hardcoded
#     app.kubernetes.io/name in selectors / pod template labels; helmify emits
#     it alongside selectorLabels (arttor/helmify#196) and the duplicate key is
#     rejected by Flux/ArgoCD strict YAML parsers
#   - metrics-service.yaml: Service name shortened from the generated
#     "-controller-manager-metrics-service" suffix and wrapped with
#     trunc 63/trimSuffix to respect the 63-char Service name limit
#   - webhook-service.yaml (and every template referencing it): name via the
#     vrouter-operator.webhookServiceName helper in _helpers.tpl (trunc-63 guard)
#   - values.yaml + deployment.yaml: manager `env` list for extra environment
#     variables of the manager container (helmify does not generate it). Do
#     not give ENABLE_WEBHOOKS=false as an example: the chart always installs
#     the webhook configurations with failurePolicy Fail, so every write of
#     the six CRDs would then fail
#   - deployment.yaml: each `env` entry is rendered with toYaml without its
#     `value` key (so an unknown key such as a typo still reaches the API
#     server and is rejected there), and `value` is added quoted: a string as
#     it is, any other value through toJson. An unquoted boolean or number in
#     a values file then renders as a string ("false", "536870912"); toYaml
#     alone renders `value: false`, which the API server rejects, and
#     toString renders a large number from a values file in e-notation,
#     because Helm reads it as float64
#   - values.yaml + deployment.yaml: manager `imagePullPolicy` field wired to
#     the container spec (helmify does not generate it)
#   - values.yaml + deployment.yaml: top-level `imagePullSecrets: []` rendered
#     into the pod spec via `with` (helmify does not generate it)
#   - values.yaml + deployment.yaml: `image.tag` defaults to `""` and falls
#     back to `.Chart.AppVersion` in the template, not a hardcoded `latest`
#   - metrics-certs.yaml removed: the metrics-certs Certificate is out of the
#     default kustomize build (config/certmanager/kustomization.yaml), because
#     nothing mounts its metrics-server-cert Secret and its DNS names were the
#     SERVICE_NAME.SERVICE_NAMESPACE placeholders
#   - the six *-crd.yaml templates: annotation `helm.sh/resource-policy: keep`,
#     so `helm uninstall` keeps the CRDs and with them every custom resource
#     (config/crd does not carry it)
bin/kustomize build config/default | helmify charts/vrouter-operator
helm package charts/vrouter-operator  # → vrouter-operator-<version>.tgz
```

## Git

Always use `git commit -s` (DCO sign-off) for all commits.

## Design spec

**Read `docs/SPEC.md` first.** It is the authoritative design document and covers CRD schemas, controller flow, provider abstraction, params merge semantics, template engine, webhook rules, QGA script execution, and RBAC requirements in detail.

**`docs/TODO.md` is the backlog.** Items there are design proposals only — do not implement anything from TODO.md unless explicitly instructed.

**`docs/proposals/`** contains detailed design proposals for future features (gRPC agent, drift detection, multi-OS support).

## Architecture

This is a **kubebuilder/operator-sdk** operator (Go module: `github.com/tjjh89017/vrouter-operator`, API group: `vrouter.kojuro.date/v1`). See `docs/SPEC.md §2` for the full architecture diagram.

### Key directories

| Path | Purpose |
|------|---------|
| `api/v1/` | CRD type definitions (flat, no subfolders) |
| `internal/controller/` | Reconcilers for all 6 CRDs |
| `internal/webhook/v1/` | Defaulting + validating webhooks for all 6 CRDs |
| `internal/provider/` | Provider interface (`types/`), factory (`provider.go`), KubeVirt impl (`kubevirt/`), Proxmox impl (`proxmox/`), vrouter-daemon gRPC impl (`daemon/`), shared QGA code (`qga/`: commands, apply script, transfer, the readiness check that KubeVirt and Proxmox share), guest OS flavors (`flavor/`), endpoint state shared by the providers (`endpoint/`) |
| `config/` | Kustomize manifests (CRDs, RBAC, webhook config) |
| `cmd/main.go` | Manager entrypoint; registers all controllers and webhooks |
| `test/e2e/` | e2e suites for one cluster (manager, KubeVirt provider, rollout); CI job "E2E KubeVirt" |
| `test/e2e-external/` | external KubeVirt e2e suite (operator cluster + remote KubeVirt cluster); CI job "E2E External KubeVirt" |
| `test/utils/` | helpers shared by both e2e packages (suite setup, kubectl wrappers, VM boot, QGA) |

### API types

Shared types live in `api/v1/shared_types.go` (ProviderConfig, SecretReference, etc.).
Provider-specific types are in `api/v1/kubevirt_types.go`, `api/v1/proxmox_types.go` (plus `api/v1/proxmoxcluster_types.go`), and `api/v1/daemon_types.go`.
Constants (finalizer name, label keys) are in `api/v1/constants.go`.

Provider identification: KubeVirt uses `KubeVirtConfig.Name` (VM name), Proxmox uses `ProxmoxConfig.VMID` (integer), vrouter-daemon uses `DaemonConfig.Address`/`AgentID`. See `docs/SPEC.md §9.6–9.8`.

### Controllers

See `docs/SPEC.md §7` for full reconcile flows and the internal vbash script template.

All controllers follow the same pattern in `Reconcile()`: check `DeletionTimestamp` → `onDelete`; ensure finalizer → `onChange`. Both helpers have signature `(ctx, req, obj) (Result, error)`.

Writes: every controller reads from the informer cache and writes with `Update` (object or status) on the copy it read, never with a merge patch, so the API server rejects a write decided from a stale copy. A conflict logs one info line that names the object and the write, and the reconcile returns the error to run again on a newer copy; controller-runtime also logs the returned error as "Reconciler error" (with a stack trace under the development logger that `cmd/main.go` sets). Exceptions: a dispatch record ("record dispatch") that a newer copy refuses because it already records a dispatch of the same generation is not returned: the VRouterConfig controller logs one info line with both handles and polls the earlier one after `execPollInterval`, because that is the normal end of a stale read; any other failure of that write is returned. A conflict of the VRouterTarget poll write ("record VM state and boot ID") is not returned; the poll runs again after about one second (`pollAfterWriteConflict`), because it reads every value of that write again from the VM and the ProxmoxCluster controller also writes the target status, so the conflict is a normal event. A fact that cannot be observed again (a dispatched pid, an exec result, a detected reboot) is written again on a newer copy for about one second, with a guard that says whether the fact still applies. The shared helpers are in `internal/controller/object_write.go` (`writeStatus`, `writeObject`, `writeStatusFact`); the VRouterConfig controller has its own equal helpers (`updateStatus`, `updateObject`, `recordFact`).

- **BindingController**: `onDelete` removes finalizer (ownerRef cascade handles VRouterConfig GC). `onChange` resolves paramsRefs and targets, merges params (`paramsRefs` in list order → `binding.params` → `target.params`, later layers override), renders templates, cleans orphans, then either writes every VRouterConfig in one pass (`spec.rollout` Disabled, the default) or hands off to the serial rollout walk (`FixedInterval`/`WaitForApplied`), which writes at most one target's config per reconcile, gated by a persisted frontier in `status.rollout`. A reference that names another namespace, or whose object does not exist, makes the binding write nothing (`Ready=False`, reason `UnresolvedReference`). Watches VRouterTemplate/VRouterTarget/VRouterParams and maps events to referencing bindings; also watches VRouterConfig create/delete/retarget to report a target conflict (`Ready=False`, reason `TargetConflict`). It writes and deletes (orphan cleanup) only the VRouterConfigs whose controller owner reference names the binding by UID, and takes over those of an earlier binding of the same name (that binding is gone); the binding label alone proves nothing. Any other VRouterConfig with a generated name is not written (`Ready=False`, reason `ConfigNotControlled`); the rollout walk stops before it, and the delete of that config, or a change of its controller owner reference, queues the binding again.
- **ProxmoxClusterController**: polls each ProxmoxCluster once per `syncInterval` and writes `proxmoxNode`, `lastRebootTime` (and `vmRunning=false` when Proxmox is unreachable) into the status of its Proxmox targets. It records `status.lastAttemptTime` before each poll; that time, not the requeue, holds back the reconciles that its own writes queue. Upgrade the CRDs with the operator: with an older ProxmoxCluster CRD the API server drops `status.lastAttemptTime` on every write, and the wait falls back to `lastSyncTime` alone.
- **VRouterTargetController**: asks `IsVMRunning` every 60 s and writes `status.vmRunning`, and for a remote KubeVirt target also `status.bootID` and `status.lastRebootTime`. Its `For` watch passes only creates and spec changes, so status writes do not start it.
- **VRouterController**: `onChange` first applies the one-config-per-target rule (only the oldest VRouterConfig of a VRouterTarget is dispatched; the others get `Applied=False`, reason `TargetConflict`, and no provider call), then runs CheckReady → generation-based apply → poll execPID. `phase` is display-only; `observedGeneration`+`execPID` drive control flow. `Applied` condition enables `kubectl wait`. Failed has no auto-retry, with one exception: a younger config of the same target that ran on the router and then stops for the conflict resets `observedGeneration` of the active config, so a Failed active config dispatches once more.

Endpoint state: `cmd/main.go` creates one `endpoint.Registry` and passes it to the VRouterConfig, VRouterTarget and ProxmoxCluster controllers and to the remote KubeVirt client cache. A Proxmox API, a remote API server (experimental) or a vrouter-daemon address that does not answer is held: calls to it fail at once with `*endpoint.UnreachableError` until one probe call answers (hold 15 s, doubling to 2 min). Only the VRouterTarget poll and the ProxmoxCluster sync probe (`provider.Options.EndpointProbes`); the VRouterConfig controller never does, so its worker never waits for a dead endpoint after the first call. A controller that gets this error returns no error and requeues, so one dead endpoint does not hold the single reconcile worker for each object behind it. VRouterConfig reports it as phase `Pending` with reason `EndpointUnreachable` and the cause of the outage, and never judges an apply in flight while its endpoint does not answer. An answer of any kind (an HTTP error status, a TLS failure, a gRPC error status) is not an outage, keeps its error and removes the report. Every Proxmox call site states whether its request is safe to repeat (GET, agent ping, read-only commands, file removal) or runs once (the file write and the start of the apply script); a request that runs once goes to the next endpoint only when it got no connection to the current one, so a guest command never runs twice. Every gated HTTP request must connect within 10 s. See `docs/SPEC.md §2.5`.

### Webhooks

Webhooks are disabled when `ENABLE_WEBHOOKS=false` (env var, checked in `cmd/main.go`).
Cross-field validation (provider type vs sub-config presence) is in `internal/webhook/v1/validation.go`.
Defaulting webhooks are no-ops; field defaults use `+kubebuilder:default=` markers. See `docs/SPEC.md §6`.

### Code generation

After editing any `api/v1/` type or kubebuilder markers, always run:
```bash
make generate   # updates zz_generated.deepcopy.go
make manifests  # updates config/crd/bases/*.yaml
```
