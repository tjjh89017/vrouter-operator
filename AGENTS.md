# AGENTS.md

This file provides guidance to coding agents when working with code in this repository. It is an index and a set of rules; `docs/SPEC.md` holds the design.

## Commands

```bash
# Build
make build           # runs manifests + generate + fmt + vet + go build
go build ./...       # quick compile check without code generation

# Code generation (run after modifying api/v1/ types or kubebuilder markers)
make generate        # regenerates zz_generated.deepcopy.go
make manifests       # regenerates CRDs, RBAC, webhook manifests in config/

# Tests
make test            # unit tests and envtest (downloads K8s binaries on first run); leaves out the e2e packages
go test ./internal/controller/... -run TestFoo  # run a single test
# e2e suites need real clusters (CI provisions them): make test-e2e runs
# test/e2e (CI job "E2E KubeVirt"), make test-e2e-external runs
# test/e2e-external (CI job "E2E External KubeVirt")

# Lint / format
make fmt             # go fmt
make vet             # go vet
make lint            # golangci-lint (downloads to bin/ on first run); lll and unparam are on, test/ is linted too

# Run locally (no webhook TLS)
ENABLE_WEBHOOKS=false go run ./cmd/main.go

# These act on the cluster of the current kubeconfig context
make install         # install CRDs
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
#     "-controller-manager-metrics-service" suffix to "<fullname>-metrics-service"
#     and wrapped with trunc 63/trimSuffix to respect the 63-char Service name limit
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
#   - Chart.yaml: `kubeVersion: ">=1.30.0-0"` (the WebSocket pod exec)
bin/kustomize build config/default | helmify charts/vrouter-operator
helm package charts/vrouter-operator  # → vrouter-operator-<version>.tgz
```

Without helmify, a CRD change can be copied into `charts/vrouter-operator/templates/<kind>-crd.yaml` by hand: keep the chart header (labels helper, `helm.sh/resource-policy: keep`) and make the `spec` equal to `config/crd/bases/`.

## Rules

- Commits: `git commit -s` (DCO sign-off), conventional-commit subjects.
- Issues: reference them with `Refs #N` only, never `Closes`, `Fixes` or `Resolves`; an issue is closed by hand after the fix is verified.
- Code comments hold only related information. Do not point from code to a section of a document or to an issue; write the reason itself.
- `docs/TODO.md` is the backlog: do not implement anything from it unless explicitly instructed. `docs/proposals/` holds design proposals.
- In-cluster KubeVirt is the primary, tested path. Remote KubeVirt (`kubevirt.kubeconfig`) is experimental: mark every remote-only feature so in the README, the SPEC and the CRD field description. Proxmox VE and vrouter-daemon have no end-to-end test in CI; documents must not claim more.
- After a change of `api/v1/` or of kubebuilder markers, run `make generate manifests` and update the chart CRDs.
- A written method for parallel pull requests with independent review, in `.claude/skills/parallel-pr-review/SKILL.md`: use it for several independent changes at once, for a change that needs an independent review, or for a large feature built on an integration branch.

## Design spec

**Read `docs/SPEC.md` first.** It is the authoritative design document and covers CRD schemas, controller flow, provider abstraction, endpoint state, params merge semantics, template engine, webhook rules, QGA script execution, and RBAC requirements in detail. `README.md` is the user guide.

## Architecture

This is a **kubebuilder** operator (Go module: `github.com/tjjh89017/vrouter-operator`, API group: `vrouter.kojuro.date/v1`). See `docs/SPEC.md §2` for the architecture.

### Key directories

| Path | Purpose |
|------|---------|
| `api/v1/` | CRD type definitions (flat, no subfolders); condition and reason constants in `constants.go` |
| `internal/controller/` | Reconcilers for all 6 CRDs (VRouterTemplate and VRouterParams are no-ops) |
| `internal/webhook/v1/` | Defaulting (no-op) and validating webhooks for all 6 CRDs |
| `internal/template/` | Template render: sprig function map without the denied functions, bounded functions, render and binding budgets, params merge |
| `internal/provider/` | Provider factory (`provider.go`); interface and shared errors (`types/`) |
| `internal/provider/kubevirt/` | KubeVirt provider: WebSocket pod exec into virt-launcher, local and remote (experimental) clients, remote client cache |
| `internal/provider/proxmox/` | Proxmox VE provider: REST API, shared HTTP clients, endpoint failover |
| `internal/provider/daemon/` | vrouter-daemon provider: gRPC ControlService client, in-memory exec handles |
| `internal/provider/qga/` | Shared QGA code of KubeVirt and Proxmox: command JSON, apply script, transfer in parts, readiness check, boot ID read, lost-pid match |
| `internal/provider/flavor/` | Guest OS flavors (`/etc/os-release` ID → router service unit) |
| `internal/provider/endpoint/` | Endpoint state shared by providers and controllers: hold, probe, connection bound |
| `config/` | Kustomize manifests (CRDs, RBAC, webhook config) |
| `charts/vrouter-operator/` | Helm chart (see the caution list above) |
| `cmd/main.go` | Manager entrypoint; registers all controllers and webhooks, creates the endpoint registry and the remote client cache |
| `test/e2e/` | e2e suites for one cluster (manager, KubeVirt provider, rollout); CI job "E2E KubeVirt" |
| `test/e2e-external/` | external KubeVirt e2e suite (operator cluster + remote KubeVirt cluster); CI job "E2E External KubeVirt" |
| `test/utils/` | helpers shared by both e2e packages (suite setup, kubectl wrappers, VM boot, QGA) |

### API types

Shared types live in `api/v1/shared_types.go` (ProviderConfig, NameRef, SecretKeyRef, SecretReference).
Provider-specific types are in `api/v1/kubevirt_types.go`, `api/v1/proxmox_types.go` (plus `api/v1/proxmoxcluster_types.go`), and `api/v1/daemon_types.go`.
Constants (finalizer name, label keys, phases, condition types, shared reasons) are in `api/v1/constants.go`; reasons used by one controller are constants of `internal/controller`.

Provider identification: KubeVirt uses `KubeVirtConfig.Name` (VM name), Proxmox uses `ProxmoxConfig.VMID` (integer), vrouter-daemon uses `DaemonConfig.Address`/`AgentID`. See `docs/SPEC.md §9.6–9.8`.

### Controllers

See `docs/SPEC.md §7` for full reconcile flows and the internal vbash script template.

All controllers follow the same pattern in `Reconcile()`: check `DeletionTimestamp` → `onDelete`; ensure finalizer → `onChange`. Both helpers have signature `(ctx, req, obj) (Result, error)`. Each controller has one reconcile worker.

- **Reads**: every read of the operator's own cluster goes through the manager client, so it comes from the informer cache; there is no uncached reader. The clients of a remote KubeVirt cluster (experimental) read that cluster directly, without a cache.
- **Writes**: every write is an `Update` (object or status) of the copy that was read, never a merge patch, so the API server rejects a write decided from a stale copy. The shared helpers are in `internal/controller/object_write.go`: `writeStatus`, `writeObject`, and `writeStatusFact` for a fact that cannot be observed again. The VRouterConfig controller has its own equal helpers (`updateStatus`, `updateObject`, `recordFact`). Each write has a name (for example `record dispatch`, `record VM state and boot ID`, `set Ready <status> <reason>`), which the conflict log line carries.
- **Conflicts**: a conflict logs one info line (kind, object, write) and the reconcile returns the error, so the manager queues the object again. A fact (a dispatched pid, an exec result, a busy reset, a detected reboot, a sync result) is written again on a newer copy for about one second, with a guard that says whether the fact still applies. Named exceptions that return no error: a dispatch record refused because a newer copy already records a dispatch of the same generation (poll again after `execPollInterval`); a conflict of the VRouterTarget poll write `record VM state and boot ID` and of its reference report (poll again after about one second, `pollAfterWriteConflict`).
- **Dispatch memory** (VRouterConfig): `recentDispatches` remembers per config the last dispatch whose record this process wrote, so a reconcile on the stale cached copy does not dispatch the same generation again; `dispatchHolds` keeps the retry interval of a generation (3 s, 30 s for vrouter-daemon); the lost-result and unconfirmed counts are in memory too. All of it is per process.
- **Clock**: each reconciler has a `Now func() time.Time` field (nil means `time.Now`) and reads the time through `r.now()`; the KubeVirt and daemon providers have a `now` field. Tests set a simulated clock; do not call `time.Now()` directly in decisions.

Per controller:

- **BindingController**: renders every target (params: `paramsRefs` in list order → `binding.params` → `target.params`, later layers override), cleans orphans, then writes every VRouterConfig in one pass (`spec.rollout` Disabled, the default) or runs the serial rollout walk (`FixedInterval`/`WaitForApplied`), which writes at most one target's config per reconcile, gated by a persisted frontier in `status.rollout`. It writes and deletes only the VRouterConfigs whose controller owner reference names the binding by UID, and takes over those of an earlier binding of the same name. `Ready` reasons: `ReconcileSucceeded`, `RolloutInProgress`, `RolloutHalted`, `TargetConflict`, `UnresolvedReference`, `ConfigNotControlled`, `ReconcileError`.
- **VRouterController**: applies the one-config-per-target rule first (only the oldest VRouterConfig of a target is dispatched), then IsVMRunning → CheckReady → poll execPID or dispatch by generation. `phase` is display-only; `observedGeneration` + `execPID` drive control flow. Failed has no auto-retry, except one more dispatch after a detected reboot or after a younger config of the target that ran on the router stops.
- **VRouterTargetController**: asks `IsVMRunning` every 60 s and writes `status.vmRunning`, and for a remote KubeVirt target also `status.bootID` and `status.lastRebootTime`; reports a target it does not use with `Ready=False`, reason `UnresolvedReference`. Its `For` watch uses `GenerationChangedPredicate`: creates, deletes and spec changes pass, status-only updates do not.
- **ProxmoxClusterController**: polls each ProxmoxCluster once per `syncInterval` (gated by `status.lastAttemptTime`) and writes `proxmoxNode`, `lastRebootTime` and, after a failed sync, `vmRunning=false` into its Proxmox targets.

Endpoint state: `cmd/main.go` creates one `endpoint.Registry` for the VRouterConfig, VRouterTarget and ProxmoxCluster controllers and the remote KubeVirt client cache. An endpoint that does not answer is held, and calls to it fail at once with `*endpoint.UnreachableError`; only the VRouterTarget poll and the ProxmoxCluster sync probe it. A controller that gets this error returns no error and requeues. Every Proxmox call site states whether its request is safe to repeat or runs once. See `docs/SPEC.md §2.5`.

### Webhooks

Webhooks are disabled when `ENABLE_WEBHOOKS=false` (env var, checked in `cmd/main.go`); only for a local run, as the chart and the manifests always install them with `failurePolicy: Fail`.
Cross-field validation (provider type vs sub-config presence, same-namespace references, name length) is in `internal/webhook/v1/validation.go`.
Defaulting webhooks are no-ops; field defaults use `+kubebuilder:default=` markers. Target-conflict and `save: false` checks are warnings, never rejections. The VRouterTarget, VRouterBinding, VRouterConfig and ProxmoxCluster validators skip an update of an object that is being deleted, so the removal of a finalizer is never rejected. See `docs/SPEC.md §6`.
