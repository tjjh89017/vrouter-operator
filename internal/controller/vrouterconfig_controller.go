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

package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	kubevirtv1 "kubevirt.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider"
	"github.com/tjjh89017/vrouter-operator/internal/provider/endpoint"
	"github.com/tjjh89017/vrouter-operator/internal/provider/qga"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// VRouterConfigReconciler reconciles a VRouterConfig object.
type VRouterConfigReconciler struct {
	client.Client
	Scheme     *runtime.Scheme
	RestConfig *rest.Config
	// unconfirmed bounds the retries of applies whose outcome is unknown.
	unconfirmed dispatchCounts
	// lost bounds the retries of applies whose result was lost.
	lost dispatchCounts
	// recent holds the last recorded dispatch of each config, so a stale
	// cached copy does not dispatch the same generation again.
	recent recentDispatches
	// kubeconfigs holds the versions of the kubeconfig Secret events.
	kubeconfigs kubeconfigEvents
	// KubeVirtClients caches clients for remote KubeVirt clusters.
	KubeVirtClients *provider.KubeVirtClientCache
	// Endpoints is the shared state of the endpoints that did not answer;
	// nil sends every call.
	Endpoints *endpoint.Registry
	// ProxmoxRequestTimeout bounds each Proxmox API request; zero means the
	// default of 30 s.
	ProxmoxRequestTimeout time.Duration
	// SkipVMIWatch turns off the local VirtualMachineInstance watch. Set it
	// when the local cluster does not serve the KubeVirt VMI kind.
	SkipVMIWatch bool
	// Now returns the current time. Tests set it to a simulated clock; nil
	// means time.Now.
	Now func() time.Time
	// readyTimeout replaces checkReadyTimeout in tests; zero means
	// checkReadyTimeout.
	readyTimeout time.Duration

	// dispatchHolds keeps a config from being dispatched again before its
	// retry interval has passed.
	dispatchHolds dispatchHolds
}

// +kubebuilder:rbac:groups=vrouter.kojuro.date,resources=vrouterconfigs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=vrouter.kojuro.date,resources=vrouterconfigs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=vrouter.kojuro.date,resources=vrouterconfigs/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods/exec,verbs=get;create
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=kubevirt.io,resources=virtualmachines;virtualmachineinstances,verbs=get;list;watch

// execPollInterval is the time between two polls of a running apply script.
const execPollInterval = 3 * time.Second

// applyRetryInterval is the least time from an apply run that must be
// retried (the router was busy, or its result was lost) to the next dispatch
// of the same generation. dispatchWait enforces it.
const applyRetryInterval = 3 * time.Second

// daemonRetryInterval is the least time between two dispatches of one
// generation when the vrouter-daemon or its connection was not available, or
// the outcome of an apply was unconfirmed. Such a failure can repeat at once,
// for every config of every agent behind the daemon, and the daemon's
// recovery (a pod restart, an agent reconnect) takes seconds to minutes; an
// unconfirmed apply may also have run on the router. One ApplyConfig call
// per config every 30 seconds keeps the load on the daemon low and still
// recovers within half a minute.
const daemonRetryInterval = 30 * time.Second

// execApplyTimeout bounds how long a dispatched apply script may run before
// the controller gives up on it and fails the config, instead of polling
// GetExecStatus forever. Without this bound, a script that never exits (a
// blocked commit lock, a hung command) pins the config in Applying with no
// failure path. This is a fixed constant rather than a CRD field for now.
const execApplyTimeout = 5 * time.Minute

func (r *VRouterConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	result, err := r.reconcile(ctx, req)
	return result, logConflict(ctx, req, err)
}

// writeConflict is a write of this controller that the API server rejected
// because the resourceVersion of the copy it was decided from is no longer
// current.
type writeConflict struct {
	write string
	// object is the VRouterConfig the write was for. It is not always the
	// reconciled one: a config in target conflict writes to the active one.
	object     k8stypes.NamespacedName
	generation int64
	err        error
}

func (e *writeConflict) Error() string { return e.write + ": " + e.err.Error() }
func (e *writeConflict) Unwrap() error { return e.err }

// updateStatus writes the status of cfg with Update. The resourceVersion of
// cfg makes the API server reject the write when cfg was stale or the
// object changed since it was read. write names the write for the log.
func (r *VRouterConfigReconciler) updateStatus(ctx context.Context, cfg *vrouterv1.VRouterConfig, write string) error {
	return asWriteConflict(r.Status().Update(ctx, cfg), cfg, write)
}

// updateObject writes the metadata and spec of cfg with Update, under the
// same resourceVersion check as updateStatus.
func (r *VRouterConfigReconciler) updateObject(ctx context.Context, cfg *vrouterv1.VRouterConfig, write string) error {
	return asWriteConflict(r.Update(ctx, cfg), cfg, write)
}

func asWriteConflict(err error, cfg *vrouterv1.VRouterConfig, write string) error {
	if !apierrors.IsConflict(err) {
		return err
	}
	return &writeConflict{write: write, object: client.ObjectKeyFromObject(cfg), generation: cfg.Generation, err: err}
}

// logConflict logs a write conflict and returns it to the manager, which
// queues the object again with its rate limiter. Every write is an Update
// with the resourceVersion of the copy read in this reconcile, so a
// conflict means that copy was stale or the object changed since: the
// write is dropped, and the next reconcile decides again from a newer copy.
func logConflict(ctx context.Context, req ctrl.Request, err error) error {
	var conflict *writeConflict
	if !errors.As(err, &conflict) {
		return err
	}
	logf.FromContext(ctx).Info("write rejected because the VRouterConfig changed since it was read; reconcile queued again",
		"kind", "VRouterConfig", "object", conflict.object.String(), "reconciled", req.String(),
		"write", conflict.write, "generation", conflict.generation)
	return fmt.Errorf("VRouterConfig %s changed since it was read: %w", conflict.object, err)
}

func (r *VRouterConfigReconciler) reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// The cached copy can lag behind the status write of the previous
	// reconcile. Every write is an Update that carries the resourceVersion
	// of this copy, so a write decided from a stale copy is rejected, and
	// the guest lock of the apply script keeps a second dispatch from
	// running while the first one runs.
	var cfg vrouterv1.VRouterConfig
	if err := r.Get(ctx, req.NamespacedName, &cfg); err != nil {
		if apierrors.IsNotFound(err) {
			r.dispatchHolds.release(req.NamespacedName)
			r.forgetCounts(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !cfg.DeletionTimestamp.IsZero() {
		r.dispatchHolds.release(req.NamespacedName)
		return r.onDelete(ctx, req, &cfg)
	}

	// Ensure finalizer is present (only for non-deleting objects).
	if !controllerutil.ContainsFinalizer(&cfg, vrouterv1.FinalizerName) {
		controllerutil.AddFinalizer(&cfg, vrouterv1.FinalizerName)
		if err := r.updateObject(ctx, &cfg, "add finalizer"); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: time.Millisecond}, nil
	}

	result, err := r.onChange(ctx, req, &cfg)
	if waitsForNoRetry(&cfg) {
		r.dispatchHolds.release(req.NamespacedName)
	}
	return result, err
}

// waitsForNoRetry reports whether cfg has no apply to retry: it is Applied
// or Failed, or its target cannot be used (another config of the target is
// the active one, the target does not exist, or a reference names another
// namespace), so cfg is not dispatched until that changes.
func waitsForNoRetry(cfg *vrouterv1.VRouterConfig) bool {
	if cfg.Status.Phase == vrouterv1.PhaseApplied || cfg.Status.Phase == vrouterv1.PhaseFailed {
		return true
	}
	cond := meta.FindStatusCondition(cfg.Status.Conditions, vrouterv1.ConditionApplied)
	return cond != nil && isTargetReport(cond.Reason)
}

func (r *VRouterConfigReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// retryAfter makes the next dispatch of the generation that cfg last
// dispatched wait for interval from now.
func (r *VRouterConfigReconciler) retryAfter(cfg *vrouterv1.VRouterConfig, interval time.Duration) {
	r.dispatchHolds.hold(client.ObjectKeyFromObject(cfg), dispatchedGeneration(cfg), r.now().Add(interval))
}

// dispatchedGeneration returns the generation of the last dispatch of cfg.
// requestReapply sets observedGeneration to 0 to ask for one more apply,
// also while a script is in flight; the dispatch it asks for, and the one
// that dispatchWait then compares with, is of the current generation.
func dispatchedGeneration(cfg *vrouterv1.VRouterConfig) int64 {
	if cfg.Status.ObservedGeneration == 0 {
		return cfg.Generation
	}
	return cfg.Status.ObservedGeneration
}

// dispatchWait returns how long cfg must still wait before it may be
// dispatched again, or zero. A script in flight is polled without a wait,
// and a config with no apply to retry is not held. A new generation is
// dispatched without a wait: the spec change is the user's intent, and if
// the router is still busy, that dispatch sets a new hold for the new
// generation.
func (r *VRouterConfigReconciler) dispatchWait(cfg *vrouterv1.VRouterConfig) time.Duration {
	if cfg.Status.ExecPID > 0 || waitsForNoRetry(cfg) {
		return 0
	}
	return r.dispatchHolds.remaining(client.ObjectKeyFromObject(cfg), cfg.Generation, r.now())
}

func (r *VRouterConfigReconciler) onChange(ctx context.Context, _ ctrl.Request, cfg *vrouterv1.VRouterConfig) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// A config that names a target of another namespace makes no provider
	// call and takes no part in the conflict rule of that target.
	if msg := targetRefRefusal(cfg); msg != "" {
		return ctrl.Result{}, r.markNotApplicable(ctx, cfg, vrouterv1.ReasonUnresolvedReference, msg,
			"mark Pending for a target reference of another namespace")
	}

	// A config in conflict makes no provider call.
	if done, err := r.stopOnTargetConflict(ctx, cfg); done || err != nil {
		return ctrl.Result{}, err
	}

	// An event can start a reconcile before the retry interval has passed:
	// the config's own status write, or a write to its target. Such a
	// reconcile makes no provider call and waits for the rest of the
	// interval.
	if remaining := r.dispatchWait(cfg); remaining > 0 {
		log.V(1).Info("waiting for the retry interval before the next dispatch", "remaining", remaining)
		return ctrl.Result{RequeueAfter: remaining}, nil
	}

	var target vrouterv1.VRouterTarget
	if err := r.Get(ctx, configTarget(cfg), &target); err != nil {
		if apierrors.IsNotFound(err) {
			// The create event of the target queues the config again (see
			// configsForTarget), so no requeue and no error: an error would
			// retry with backoff and log each retry.
			return ctrl.Result{}, r.markNotApplicable(ctx, cfg, reasonTargetNotFound,
				fmt.Sprintf("VRouterTarget %s does not exist; the configuration is applied when it is created",
					configTarget(cfg)), "mark Pending while the target does not exist")
		}
		return ctrl.Result{}, fmt.Errorf("get target %q: %w", cfg.Spec.TargetRef.Name, err)
	}
	// A copy from before a dispatch that this process has just recorded:
	// the cache has not caught up yet, and the copy with the record queues
	// a reconcile. This one makes no provider call and no write, because a
	// write on the stale copy would only be rejected.
	if pid := r.recent.holdsBack(cfg, &target, r.now()); pid != 0 {
		log.V(1).Info("dispatch recorded, waiting for the cache to show it",
			"pid", pid, "generation", cfg.Generation, "requeueAfter", execPollInterval)
		return ctrl.Result{RequeueAfter: execPollInterval}, nil
	}
	// A spec change of the target queues the config again.
	if msg := clusterRefRefusal(&target); msg != "" {
		return ctrl.Result{}, r.markNotApplicable(ctx, cfg, vrouterv1.ReasonUnresolvedReference,
			fmt.Sprintf("VRouterTarget %s is not used: %s", configTarget(cfg), msg),
			"mark Pending for a target that is not used")
	}

	// A rotated kubeconfig: wait until the cache that the provider reads the
	// Secret from shows the version of the event, so the clients are not
	// built from the old one.
	if r.kubeconfigs.behind(ctx, r.Client, &target, r.now()) {
		log.V(1).Info("kubeconfig Secret not yet in the cache, reading it again", "requeueAfter", kubeconfigRecheck)
		return ctrl.Result{RequeueAfter: kubeconfigRecheck}, nil
	}

	// The target can be used now: a report that it could not be used goes.
	// The removal is made on cfg only; writeReportRemoval writes it, in the
	// record of a dispatch or on its own.
	read := cfg.DeepCopy()
	removeTargetReport(cfg)

	prov, err := provider.New(ctx, &target, r.Client, provider.Options{
		RestConfig: r.RestConfig, KubeVirtClients: r.KubeVirtClients,
		Endpoints: r.Endpoints, ProxmoxRequestTimeout: r.ProxmoxRequestTimeout,
	})
	if errors.Is(err, providertypes.ErrInvalidTarget) {
		// The target names something that the operator must not reach. It
		// stays so until its spec changes, and that change queues the config
		// again, so the refusal is reported like a reference to another
		// namespace and not retried. The report is decided on the copy that
		// was read, so an unchanged report is not written again.
		read.DeepCopyInto(cfg)
		return ctrl.Result{}, r.markNotApplicable(ctx, cfg, vrouterv1.ReasonUnresolvedReference,
			fmt.Sprintf("VRouterTarget %s is not used: %s", configTarget(cfg), err),
			"mark Pending for a target that is not used")
	}
	if err != nil {
		return r.writeReportRemoval(ctx, read, cfg, ctrl.Result{}, fmt.Errorf("build provider: %w", err))
	}
	result, err := r.dispatchIfRunning(ctx, cfg, prov, &target)
	return r.writeReportRemoval(ctx, read, cfg, result, err)
}

// writeReportRemoval writes the removal of the reports that a reconcile made
// on cfg only (the report that the target could not be used, and the
// endpoint report once the endpoint answered) when no status write of the
// reconcile carried it. A reconcile that dispatches carries the removal in
// the write that records the dispatch: a status write of its own before the
// dispatch would queue the config again, and that reconcile could read the
// copy without the dispatch record from the cache and dispatch a second
// time. read is the copy that the reconcile read.
//
// When a write of the reconcile succeeded, it carried the removal, because
// each write sends the whole status of cfg. When a write was rejected, the
// next reconcile decides again, so nothing is written here. Otherwise only
// the removal is written, on the copy that was read.
func (r *VRouterConfigReconciler) writeReportRemoval(ctx context.Context, read, cfg *vrouterv1.VRouterConfig,
	result ctrl.Result, err error) (ctrl.Result, error) {
	var conflict *writeConflict
	if cfg.ResourceVersion != read.ResourceVersion || errors.As(err, &conflict) {
		return result, err
	}
	removal := read.DeepCopy()
	removed := false
	if hasTargetReport(read) && !hasTargetReport(cfg) {
		removed = removeTargetReport(removal)
	}
	if hasEndpointReport(read) && !hasEndpointReport(cfg) {
		removed = removeEndpointReport(removal) || removed
	}
	if !removed {
		return result, err
	}
	if writeErr := r.updateStatus(ctx, removal, "remove a report of an earlier wait"); writeErr != nil {
		return ctrl.Result{}, errors.Join(err, writeErr)
	}
	removal.DeepCopyInto(cfg)
	return result, err
}

// hasEndpointReport reports whether c carries the report of
// setEndpointUnreachable.
func hasEndpointReport(c *vrouterv1.VRouterConfig) bool {
	deferred := meta.FindStatusCondition(c.Status.Conditions, vrouterv1.ConditionApplyDeferred)
	return deferred != nil && deferred.Reason == reasonEndpointUnreachable
}

// hasTargetReport reports whether c carries a report that its target could
// not be used.
func hasTargetReport(c *vrouterv1.VRouterConfig) bool {
	cond := meta.FindStatusCondition(c.Status.Conditions, vrouterv1.ConditionApplied)
	return cond != nil && isTargetReport(cond.Reason)
}

// dispatchIfRunning is the part of onChange after the provider is built:
// the VM state, then the readiness check and the dispatch or poll. It is
// factored out so tests can drive it with a fake Provider.
func (r *VRouterConfigReconciler) dispatchIfRunning(ctx context.Context, cfg *vrouterv1.VRouterConfig,
	prov provider.Provider, target *vrouterv1.VRouterTarget) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// Check whether the VM is running; if stopped, return without requeue.
	// The VRouterTarget controller polls IsVMRunning every 60 s and writes
	// Status.VMRunning; that status change triggers a configsForTarget watch
	// event which will re-enqueue this VRouterConfig when the VM comes back.
	running, err := prov.IsVMRunning(ctx)
	if unreachable, ok := asUnreachable(err); ok {
		return r.waitForEndpoint(ctx, cfg, dispatchDue(cfg, target), unreachable)
	}
	// Any other outcome, an error answer too, shows that the endpoint
	// answers again. A reconcile that goes on to the readiness check removes
	// the report after that check: an endpoint that answers the VM status
	// and not the guest agent calls keeps its report without two writes.
	if err != nil || !running {
		if clearErr := r.clearEndpointUnreachable(ctx, cfg); clearErr != nil {
			return ctrl.Result{}, errors.Join(err, clearErr)
		}
	}
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("check VM running: %w", err)
	}
	if !running {
		log.Info("VM is stopped, skipping reconcile")
		if isRemoteKubeVirt(target) {
			// No local VMI event announces a remote VM start, and the
			// target's vmRunning may not change if the VM restarts between
			// two target polls, so poll here too.
			return ctrl.Result{RequeueAfter: vmRunningPollInterval}, nil
		}
		if isLocalKubeVirt(target) {
			return ctrl.Result{}, r.markVMStopped(ctx, cfg)
		}
		return ctrl.Result{}, nil
	}

	return r.checkReadyAndDispatch(ctx, cfg, prov, target)
}

// markVMStopped resets an Applied config of a local KubeVirt target whose VM
// is not running to Pending, so the start of the VM applies it again. Such a
// target records no reboot time, and the reset of a failed readiness check
// needs a reconcile while the router boots, which a busy worker or an
// operator restart can miss. Proxmox and remote KubeVirt targets are not
// reset: the reboot time of the start forces their one new apply, and a
// reset as well would apply twice. A Failed config stays Failed.
func (r *VRouterConfigReconciler) markVMStopped(ctx context.Context, cfg *vrouterv1.VRouterConfig) error {
	if cfg.Status.Phase != vrouterv1.PhaseApplied {
		return nil
	}
	cfg.Status.Phase = vrouterv1.PhasePending
	meta.SetStatusCondition(&cfg.Status.Conditions, metav1.Condition{
		Type:               vrouterv1.ConditionApplied,
		Status:             metav1.ConditionFalse,
		Reason:             reasonVMNotRunning,
		Message:            "the VM is not running; the configuration is applied again when it runs",
		ObservedGeneration: cfg.Status.ObservedGeneration,
	})
	return r.updateStatus(ctx, cfg, "mark Pending after the VM stopped")
}

// checkReadyAndDispatch implements steps 1-3 of onChange: the CheckReady
// pre-check, followed by dispatch-or-poll. It is factored out of onChange,
// like dispatchOrPoll, so it can be exercised directly in tests with a fake
// Provider, without needing a real provider.New target (which performs live
// network calls in CheckReady/IsVMRunning).
func (r *VRouterConfigReconciler) checkReadyAndDispatch(ctx context.Context, cfg *vrouterv1.VRouterConfig, prov provider.Provider, target *vrouterv1.VRouterTarget) (ctrl.Result, error) {
	// Backfill execStartedTime for an in-flight exec that predates the field
	// (see stampExecStartedTimeIfMissing) before either branch below reads
	// it, so both the CheckReady-failure timeout check and pollExecStatus's
	// own timeout check always have a start time to measure against.
	if err := r.stampExecStartedTimeIfMissing(ctx, cfg); err != nil {
		return ctrl.Result{}, err
	}

	// Step 1: pre-check — QGA ping, then poll vyos-router.service SubState
	// until it reports "exited" (oneshot unit; "finished" != "is-active/running").
	readyCtx, cancel := context.WithTimeout(ctx, cmp.Or(r.readyTimeout, checkReadyTimeout))
	err := prov.CheckReady(readyCtx)
	cancel()
	if unreachable, ok := asUnreachable(err); ok {
		return r.waitForEndpoint(ctx, cfg, dispatchDue(cfg, target), unreachable)
	}
	// Any other outcome, an error answer too, shows that the endpoint
	// answers again. The removal is made on cfg only: the write that records
	// a dispatch carries it, and writeReportRemoval writes it when no write
	// of this reconcile does.
	removeEndpointReport(cfg)
	if err != nil {
		return r.handleCheckReadyFailure(ctx, cfg, err)
	}

	// Steps 2-3: poll a running script, or decide whether to (re-)dispatch.
	return r.dispatchOrPoll(ctx, cfg, prov, target)
}

// stampExecStartedTimeIfMissing backfills status.execStartedTime for an
// in-flight exec (execPID > 0) that has none recorded. This is an upgrade
// edge: a config left mid-apply by a controller version that predates the
// execStartedTime field would otherwise have no start time to measure the
// apply timeout against — in either handleCheckReadyFailure or
// pollExecStatus — and so would never time out. Stamping "now" starts the
// clock late rather than never; the exec is bounded by execApplyTimeout from
// this point on.
func (r *VRouterConfigReconciler) stampExecStartedTimeIfMissing(ctx context.Context, cfg *vrouterv1.VRouterConfig) error {
	if cfg.Status.ExecPID == 0 || cfg.Status.ExecStartedTime != nil {
		return nil
	}
	now := metav1.NewTime(r.now())
	cfg.Status.ExecStartedTime = &now
	return r.updateStatus(ctx, cfg, "stamp exec start time")
}

// dispatchOrPoll implements steps 2-3 of onChange: if a script is already
// running, poll it; otherwise decide whether the current generation (or a
// target reboot) requires a fresh apply dispatch. It is factored out of
// onChange so it can be exercised directly in tests with a fake Provider,
// without needing a real provider.New target (which performs live network
// calls in CheckReady/IsVMRunning).
func (r *VRouterConfigReconciler) dispatchOrPoll(ctx context.Context, cfg *vrouterv1.VRouterConfig, prov provider.Provider, target *vrouterv1.VRouterTarget) (ctrl.Result, error) {
	// Step 2: check for a running script first.
	if cfg.Status.ExecPID > 0 {
		// A reboot after the start of the last exec whose result was lost
		// explains that loss: the guest agent forgot the pid. The count of
		// lost results starts again, so reboots during applies do not end in
		// Failed for a healthy router; this holds also when the target
		// records the reboot only after the next dispatch, as a target that
		// learns the boot time from the guest does. An apply that restarts
		// only the guest agent records no reboot, so its lost results are
		// still counted.
		if r.lost.rebootSinceLast(cfg, target.Status.LastRebootTime) {
			r.lost.forget(client.ObjectKeyFromObject(cfg))
		}
		return r.pollExecStatus(ctx, cfg, prov)
	}

	if !dispatchDue(cfg, target) {
		return ctrl.Result{}, nil
	}

	if done, err := r.confirmTargetFree(ctx, cfg); done || err != nil {
		return ctrl.Result{}, err
	}

	// Step 3: phase is Pending or spec changed — render and apply.
	return r.applyConfig(ctx, cfg, prov, rebootHandledTime(target, r.now()))
}

// confirmTargetFree runs just before a dispatch and decides the conflict rule
// again, because the readiness check before it can take seconds, and a config
// that sorts first can arrive in the cache meanwhile. It returns true, after
// recording the conflict, when the dispatch must not happen.
func (r *VRouterConfigReconciler) confirmTargetFree(ctx context.Context, cfg *vrouterv1.VRouterConfig) (bool, error) {
	return r.stopOnTargetConflict(ctx, cfg)
}

// dispatchDue reports whether the next step for cfg is a new apply dispatch:
// no script is in flight, and the current generation is not conclusively
// done (Applied or Failed) or a target reboot asks for a re-apply.
//
// If the VM was rebooted more recently than the last reboot-forced apply we
// dispatched, re-apply as if observedGeneration were reset.
// shouldForceReapplyForReboot only fires for a reboot we have not yet
// dispatched an attempt for, so a single reboot forces at most one re-apply —
// even if that apply fails — instead of hot-looping, because a Failed config
// is never retried automatically.
func dispatchDue(cfg *vrouterv1.VRouterConfig, target *vrouterv1.VRouterTarget) bool {
	if cfg.Status.ExecPID > 0 {
		return false
	}
	effectiveObservedGen := cfg.Status.ObservedGeneration
	if shouldForceReapplyForReboot(cfg.Status.LastRebootHandledTime, target.Status.LastRebootTime) {
		effectiveObservedGen = 0
	}
	return cfg.Generation != effectiveObservedGen ||
		(cfg.Status.Phase != vrouterv1.PhaseApplied && cfg.Status.Phase != vrouterv1.PhaseFailed)
}

// stopOnTargetConflict lists the VRouterConfigs from the cache and, when
// another config is the active one of cfg's target, records the conflict on
// cfg and returns true: the reconcile must then stop without any provider
// call. It does not requeue. A create, delete or retarget of another config of
// the same target queues cfg again (see configsOnSameTarget).
//
// The informer delivers the VRouterConfig events in order, so when cfg is
// reconciled the cache holds every config created before cfg. A config can
// still learn late that it is not the active one: after a tie in
// creationTimestamp that the name decides against it, or when an older config
// is retargeted onto its target. If cfg has already run its apply on the
// router, the router may hold cfg's configuration, so the active config is
// made to apply once more (see requestReapply). cfg drops its exec handle and
// makes no further call to the router.
func (r *VRouterConfigReconciler) stopOnTargetConflict(ctx context.Context, cfg *vrouterv1.VRouterConfig) (bool, error) {
	configs, err := listAllConfigs(ctx, r.Client)
	if err != nil {
		return false, err
	}
	active := activeConfigOtherThan(cfg, configs)
	if active == nil {
		return false, nil
	}
	msg := targetConflictMessage(cfg, active)
	cond := meta.FindStatusCondition(cfg.Status.Conditions, vrouterv1.ConditionApplied)
	if cfg.Status.Phase == vrouterv1.PhasePending && cfg.Status.ExecPID == 0 && cfg.Status.Message == msg &&
		cond != nil && cond.Reason == vrouterv1.ReasonTargetConflict && cond.Message == msg &&
		cond.ObservedGeneration == cfg.Generation &&
		meta.FindStatusCondition(cfg.Status.Conditions, vrouterv1.ConditionApplyDeferred) == nil {
		return true, nil
	}
	logf.FromContext(ctx).Info("not applying: an older VRouterConfig uses the same target",
		"target", configTarget(cfg).String(), "active", client.ObjectKeyFromObject(active).String())
	if ranOnRouter(cfg) {
		if err := r.requestReapply(ctx, active); err != nil {
			return true, err
		}
	}
	// A busy retry of cfg ends here too: the conflict wins, and the
	// ApplyDeferred condition no longer applies to a config that is not
	// dispatched. Its count of unconfirmed dispatches ends with it.
	cfg.Status.Phase = vrouterv1.PhasePending
	cfg.Status.ExecPID = 0
	cfg.Status.ExecStartedTime = nil
	cfg.Status.Message = msg
	meta.RemoveStatusCondition(&cfg.Status.Conditions, vrouterv1.ConditionApplyDeferred)
	meta.SetStatusCondition(&cfg.Status.Conditions, metav1.Condition{
		Type:               vrouterv1.ConditionApplied,
		Status:             metav1.ConditionFalse,
		Reason:             vrouterv1.ReasonTargetConflict,
		Message:            msg,
		ObservedGeneration: cfg.Generation,
	})
	if err := r.updateStatus(ctx, cfg, "record target conflict"); err != nil {
		return true, err
	}
	r.forgetCounts(client.ObjectKeyFromObject(cfg))
	return true, nil
}

// ranOnRouter reports whether cfg has started an apply on the router that its
// status still records: a script in flight, one that ran to success, or one
// that failed after it reached the guest. A failed run can still have
// changed the router: a failure marker after a commit that exited 0, or a
// run that timed out and still runs in the guest. A failed transfer
// (TransferFailed) counts as a run too: its start command ran in the guest.
// Only ConfigTooLarge fails before any script reaches the guest. A config
// that waits for a new apply because a younger config ran after it (reason
// ReapplyRequested, phase Pending) has run on the router too.
func ranOnRouter(cfg *vrouterv1.VRouterConfig) bool {
	if cond := meta.FindStatusCondition(cfg.Status.Conditions, vrouterv1.ConditionApplied); cond != nil &&
		cond.Reason == reasonReapplyRequested {
		return true
	}
	switch cfg.Status.Phase {
	case vrouterv1.PhaseApplying, vrouterv1.PhaseApplied:
		return true
	case vrouterv1.PhaseFailed:
		cond := meta.FindStatusCondition(cfg.Status.Conditions, vrouterv1.ConditionApplied)
		return cond == nil || cond.Reason != reasonConfigTooLarge
	}
	return cfg.Status.ExecPID > 0
}

// requestReapply makes the active config apply once more, after any script
// it has in flight: it resets status.observedGeneration, so the generation
// check dispatches again. The apply loads the full configuration, so an
// extra apply gives the same result. A Failed active config dispatches once
// more too: the router may hold the configuration of the caller.
//
// This is a decision from the cached copy of the active config, not a fact,
// so a conflict is returned and not retried here. The caller has not yet
// recorded its own conflict, so the next reconcile of the caller still sees
// that it ran on the router and asks again, on a newer copy. A record of the
// active config that lands in between (a dispatch or an exec result) keeps
// the reset or is itself rejected; either way the active config dispatches
// once more, and the guest lock makes that run wait for any run still in
// the guest.
//
// The write is made even when the cached copy already shows
// observedGeneration 0: that copy can be stale, and only the resourceVersion
// check of the write shows that it is current. An unchanged status is not
// written again by the API server.
//
// With no script in flight, the same write sets phase Pending and
// Applied=False, so `kubectl wait --for=condition=Applied` and a rollout that
// waits for Applied do not pass on a result that the router may no longer
// hold. A script in flight keeps its Applying report until its result.
func (r *VRouterConfigReconciler) requestReapply(ctx context.Context, active *vrouterv1.VRouterConfig) error {
	logf.FromContext(ctx).Info("asking the active VRouterConfig to apply again",
		"active", client.ObjectKeyFromObject(active).String())
	r.recent.forget(client.ObjectKeyFromObject(active))
	reapply := active.DeepCopy()
	reapply.Status.ObservedGeneration = 0
	if reapply.Status.ExecPID == 0 {
		reapply.Status.Phase = vrouterv1.PhasePending
		reapply.Status.Message = reapplyRequestedMessage
		meta.SetStatusCondition(&reapply.Status.Conditions, metav1.Condition{
			Type:               vrouterv1.ConditionApplied,
			Status:             metav1.ConditionFalse,
			Reason:             reasonReapplyRequested,
			Message:            reapply.Status.Message,
			ObservedGeneration: reapply.Generation,
		})
	}
	return r.updateStatus(ctx, reapply, "ask the active VRouterConfig to apply again")
}

// removeTargetReport removes from c a report that the target could not be
// used, once it can be used: the conflict report of a config that has become
// the active one of its target, so that its status no longer names a config
// that may be gone, the report of a missing target, and the report of a
// reference to another namespace. Phase stays Pending, so the generation
// check dispatches the apply. It reports whether c had such a report.
func removeTargetReport(c *vrouterv1.VRouterConfig) bool {
	if !hasTargetReport(c) {
		return false
	}
	c.Status.Message = ""
	meta.RemoveStatusCondition(&c.Status.Conditions, vrouterv1.ConditionApplied)
	return true
}

// isTargetReport reports whether reason is the Applied=False reason of a
// config whose target cannot be used: such a config is not dispatched until
// the cause changes, and an event of the target or of another config queues
// it then.
func isTargetReport(reason string) bool {
	return reason == vrouterv1.ReasonTargetConflict || reason == reasonTargetNotFound ||
		reason == vrouterv1.ReasonUnresolvedReference
}

// markNotApplicable records that cfg is not applied, for reason, and
// returns: phase Pending, the exec handle dropped, Applied=False with msg,
// and no ApplyDeferred condition, which belongs to dispatches that are
// repeated. No provider can reach the exec of such a config, so its handle
// and its count of unconfirmed dispatches end. The status is written only
// when it changes, so a repeated reconcile writes nothing.
func (r *VRouterConfigReconciler) markNotApplicable(ctx context.Context, cfg *vrouterv1.VRouterConfig,
	reason, msg, write string) error {
	before := cfg.Status.DeepCopy()
	cfg.Status.Phase = vrouterv1.PhasePending
	cfg.Status.ExecPID = 0
	cfg.Status.ExecStartedTime = nil
	cfg.Status.Message = statusMessage(msg)
	meta.RemoveStatusCondition(&cfg.Status.Conditions, vrouterv1.ConditionApplyDeferred)
	meta.SetStatusCondition(&cfg.Status.Conditions, metav1.Condition{
		Type:               vrouterv1.ConditionApplied,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            cfg.Status.Message,
		ObservedGeneration: cfg.Generation,
	})
	if equality.Semantic.DeepEqual(before, &cfg.Status) {
		return nil
	}
	logf.FromContext(ctx).Info("not applying", "reason", reason, "message", cfg.Status.Message)
	if err := r.updateStatus(ctx, cfg, write); err != nil {
		return err
	}
	r.forgetCounts(client.ObjectKeyFromObject(cfg))
	return nil
}

// shouldForceReapplyForReboot decides whether a target reboot should force a
// fresh apply attempt for this generation. It returns true only when the
// target has rebooted more recently than the last reboot-forced dispatch
// recorded in lastRebootHandledTime, so a given reboot forces at most one
// re-apply attempt — regardless of whether that attempt later succeeds or
// fails. Callers must stamp lastRebootHandledTime at dispatch time (not only
// on success) so a failing apply does not get re-dispatched on every
// reconcile.
func shouldForceReapplyForReboot(lastRebootHandledTime, targetLastRebootTime *metav1.Time) bool {
	if targetLastRebootTime == nil {
		return false
	}
	if lastRebootHandledTime == nil {
		return true
	}
	return lastRebootHandledTime.Before(targetLastRebootTime)
}

// handleCheckReadyFailure is step 1's failure path, called by
// checkReadyAndDispatch whenever CheckReady returns an error. It is factored
// out of checkReadyAndDispatch so it can be exercised directly in tests
// without a real provider.
//
// If an exec is in flight (status.execPID > 0) and it has been running
// longer than execApplyTimeout, the router being unreachable does not
// excuse the apply from its timeout: without this check, a persistently
// failing CheckReady would return early on every reconcile and
// dispatchOrPoll/pollExecStatus — which normally owns the apply-timeout
// evaluation — would never run, pinning the config in Applying forever
// against a dead router even though the timeout clock (execStartedTime)
// exists. In that case this delegates to the same failApplyTimeout helper
// pollExecStatus uses, so both timeout triggers converge on identical
// status/condition semantics. Otherwise (not yet timed out, or no exec in
// flight), this falls through to the pre-existing handleRouterNotReady
// behavior unchanged.
func (r *VRouterConfigReconciler) handleCheckReadyFailure(ctx context.Context, cfg *vrouterv1.VRouterConfig, checkReadyErr error) (ctrl.Result, error) {
	if cfg.Status.ExecPID > 0 && cfg.Status.ExecStartedTime != nil &&
		r.now().Sub(cfg.Status.ExecStartedTime.Time) > execApplyTimeout {
		msg := fmt.Sprintf("apply timed out after %s (router unreachable: %s)", execApplyTimeout, checkReadyErr.Error())
		return r.failApplyTimeout(ctx, cfg, msg)
	}
	return r.handleRouterNotReady(ctx, cfg, checkReadyErr)
}

// handleRouterNotReady handles a CheckReady failure that is not (yet) an
// apply timeout: the router did not pass CheckReady (QGA unreachable, or
// vyos-router.service not yet up — commonly because the VM is mid-reboot).
// It is factored out of checkReadyAndDispatch so it can be exercised
// directly in tests without a real provider.
//
// If the config was previously Applied, that result can no longer be
// trusted: phase resets to Pending so the generation check in dispatchOrPoll
// re-applies once the router is ready again. The Applied condition must drop
// to False in the same patch, not just once the re-apply is actually
// dispatched — otherwise a stale True condition would let
// `kubectl wait --for=condition=Applied` report success for the entire
// (potentially long) window the router stays unreachable, the same
// stale-condition problem the condition exists to avoid (see bc025da).
func (r *VRouterConfigReconciler) handleRouterNotReady(ctx context.Context, cfg *vrouterv1.VRouterConfig, checkReadyErr error) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	log.Info("router not ready, will retry", "reason", checkReadyErr.Error())

	if cfg.Status.Phase == vrouterv1.PhaseApplied {
		cfg.Status.Phase = vrouterv1.PhasePending
		meta.SetStatusCondition(&cfg.Status.Conditions, metav1.Condition{
			Type:   vrouterv1.ConditionApplied,
			Status: metav1.ConditionFalse,
			Reason: "RouterNotReady",
			Message: statusMessage(fmt.Sprintf("router not ready, previous apply is no longer trusted: %s",
				checkReadyErr.Error())),
			ObservedGeneration: cfg.Status.ObservedGeneration,
		})
		if err := r.updateStatus(ctx, cfg, "mark Pending after router not ready"); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
}

func (r *VRouterConfigReconciler) onDelete(ctx context.Context, _ ctrl.Request, cfg *vrouterv1.VRouterConfig) (ctrl.Result, error) {
	controllerutil.RemoveFinalizer(cfg, vrouterv1.FinalizerName)
	if err := r.updateObject(ctx, cfg, "remove finalizer"); err != nil {
		return ctrl.Result{}, err
	}
	r.forgetCounts(client.ObjectKeyFromObject(cfg))
	return ctrl.Result{}, nil
}

// failApplyTimeout transitions cfg to Failed with reason ApplyTimeout,
// clearing the exec handle so a later generation change or reboot can
// dispatch a fresh attempt through the normal path, and does NOT requeue for
// retry (Failed has no auto-retry, same as any other apply failure). It is
// shared by pollExecStatus (an in-flight exec that has produced no result
// within execApplyTimeout) and handleCheckReadyFailure (the router itself
// has been unreachable past execApplyTimeout while an exec was in flight) so
// both timeout triggers converge on identical status/condition semantics.
func (r *VRouterConfigReconciler) failApplyTimeout(ctx context.Context, cfg *vrouterv1.VRouterConfig, msg string) (ctrl.Result, error) {
	meta.RemoveStatusCondition(&cfg.Status.Conditions, vrouterv1.ConditionApplyDeferred)
	cfg.Status.ExecPID = 0
	cfg.Status.ExecStartedTime = nil
	cfg.Status.Phase = vrouterv1.PhaseFailed
	cfg.Status.Message = statusMessage(msg)
	meta.SetStatusCondition(&cfg.Status.Conditions, metav1.Condition{
		Type:               vrouterv1.ConditionApplied,
		Status:             metav1.ConditionFalse,
		Reason:             reasonApplyTimeout,
		Message:            cfg.Status.Message,
		ObservedGeneration: cfg.Status.ObservedGeneration,
	})
	return ctrl.Result{}, r.forgetAfter(cfg, r.updateStatus(ctx, cfg, "mark Failed on apply timeout"))
}

// pollExecStatus checks the running script and updates status accordingly.
func (r *VRouterConfigReconciler) pollExecStatus(ctx context.Context, cfg *vrouterv1.VRouterConfig, prov provider.Provider) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	status, err := prov.GetExecStatus(ctx, cfg.Status.ExecPID)
	if unreachable, ok := asUnreachable(err); ok {
		// No answer is no news of the exec: it is neither failed nor lost,
		// and its apply timeout is judged only on an answer.
		return r.waitForEndpoint(ctx, cfg, false, unreachable)
	}
	switch {
	case errors.Is(err, providertypes.ErrApplyRejected):
		return r.failExecError(ctx, cfg, reasonApplyRejected, err)
	case errors.Is(err, providertypes.ErrApplyUnavailable):
		return r.resetForRetry(ctx, cfg, reasonDaemonUnavailable, err)
	case errors.Is(err, providertypes.ErrApplyUnconfirmed):
		return r.retryUnconfirmed(ctx, cfg, err)
	}
	if err != nil && errors.Is(err, providertypes.ErrExecResultLost) {
		return r.handleLostResult(ctx, cfg, err)
	}

	// Not yet a confirmed exit: either GetExecStatus itself failed (a
	// transient error, e.g. a network blip; a pid that the guest agent no
	// longer knows is reported as lost and handled above) or it succeeded but
	// reports the script as still running. Either way, this exec has not produced a
	// result yet, so the same execApplyTimeout bound must apply: without
	// this check here, a persistently erroring GetExecStatus would return
	// early on every reconcile and never reach the timeout logic, leaving
	// the config stuck in Applying forever (with ExecPID>0 also preventing
	// the generation check from ever running) — the exact deadlock this
	// timeout and the lost-result recovery above both exist to prevent.
	if err != nil || !status.Exited {
		if execStarted := cfg.Status.ExecStartedTime; execStarted != nil && r.now().Sub(execStarted.Time) > execApplyTimeout {
			// The script has been running longer than execApplyTimeout with no
			// sign of exiting (e.g. a blocked commit lock or a hung command)
			// or confirmed result (persistent GetExecStatus errors). Give up
			// on this exec so it does not pin the config in Applying forever:
			// fail the config, clear execPID/ExecStartedTime so a later
			// generation change or reboot can dispatch a fresh attempt
			// through the normal path, and do NOT requeue for retry (Failed
			// has no auto-retry, same as any other apply failure).
			msg := fmt.Sprintf("apply timed out after %s", execApplyTimeout)
			if err != nil {
				msg = fmt.Sprintf("apply timed out after %s (last error polling exec status: %s)", execApplyTimeout, err.Error())
			}
			log.Info("apply exec timed out, marking failed", "pid", cfg.Status.ExecPID, "startedAt", execStarted.Time, "timeout", execApplyTimeout, "lastPollErr", err)
			return r.failApplyTimeout(ctx, cfg, msg)
		}

		if err != nil {
			return ctrl.Result{}, fmt.Errorf("get exec status: %w", err)
		}

		if cfg.Status.Phase != vrouterv1.PhaseApplying {
			cfg.Status.Phase = vrouterv1.PhaseApplying
			if err := r.updateStatus(ctx, cfg, "mark Applying"); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{RequeueAfter: execPollInterval}, nil
	}

	if status.IsApplyBusy() {
		return r.resetApplyBusy(ctx, cfg)
	}

	// Script exited — record the result. The provider has released it, so
	// a conflict must not drop the record: recordFact writes it again on a
	// newer copy that still shows this exec.
	marker, markerFailed := qga.ApplyOutputIndicatesFailure(status.Stdout + "\n" + status.Stderr)
	if status.Succeeded() && !markerFailed {
		log.Info("config applied successfully")
	} else {
		log.Info("config apply failed", "exitCode", status.ExitCode, "signal", status.Signal, "marker", marker, "stderr", status.Stderr)
	}
	pid := cfg.Status.ExecPID
	now := metav1.NewTime(r.now())
	return ctrl.Result{}, r.forgetAfter(cfg, r.recordFact(ctx, cfg, "record exec result",
		func(c *vrouterv1.VRouterConfig, retry bool) bool {
			if retry && c.Status.ExecPID != pid {
				return false
			}
			setExecResult(c, status, marker, markerFailed, now)
			return true
		}))
}

// handleLostResult handles an exec whose result is gone for good: the
// operator restarted and lost its in-memory handles, or the guest agent no
// longer knows the pid (it restarted, for example after a guest reboot, or
// the remote API server cut the output). Polling the same handle never
// succeeds, so the handle is dropped and the generation is dispatched again
// after applyRetryInterval, until maxLostResults dispatches of the
// generation lost their result; then the config is Failed with reason
// ResultLost. A cached copy with a stale execPID also lands here: an
// earlier reconcile read the result of that pid, and the provider released
// it. The write of that stale copy is rejected with a conflict, so a lost
// result is counted only when its write succeeds; the next reconcile sees
// the same pid on a newer copy and counts it then.
func (r *VRouterConfigReconciler) handleLostResult(ctx context.Context, cfg *vrouterv1.VRouterConfig,
	lostErr error) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	if n := r.lost.count(cfg) + 1; n >= maxLostResults {
		log.Info("exec result lost, marking failed", "pid", cfg.Status.ExecPID, "dispatches", n, "reason", lostErr.Error())
		meta.RemoveStatusCondition(&cfg.Status.Conditions, vrouterv1.ConditionApplyDeferred)
		cfg.Status.ExecPID = 0
		cfg.Status.ExecStartedTime = nil
		cfg.Status.Phase = vrouterv1.PhaseFailed
		cfg.Status.Message = statusMessage(fmt.Sprintf(
			"the result of %d dispatches of generation %d was lost; the router may have applied the configuration; "+
				"last error: %s", n, dispatchedGeneration(cfg), lostErr.Error()))
		meta.SetStatusCondition(&cfg.Status.Conditions, metav1.Condition{
			Type:               vrouterv1.ConditionApplied,
			Status:             metav1.ConditionFalse,
			Reason:             reasonResultLost,
			Message:            cfg.Status.Message,
			ObservedGeneration: cfg.Status.ObservedGeneration,
		})
		return ctrl.Result{}, r.forgetAfter(cfg, r.updateStatus(ctx, cfg, "mark Failed after lost results"))
	}
	log.Info("exec result lost, resetting to re-dispatch", "pid", cfg.Status.ExecPID, "reason", lostErr.Error())
	started := cfg.Status.ExecStartedTime
	cfg.Status.ExecPID = 0
	cfg.Status.ExecStartedTime = nil
	cfg.Status.Phase = vrouterv1.PhasePending
	cfg.Status.Message = "previous apply result was lost; re-applying"
	if err := r.updateStatus(ctx, cfg, "reset to Pending after a lost result"); err != nil {
		return ctrl.Result{}, err
	}
	r.lost.addStarted(cfg, started)
	// The status write queues the config again at once. Without the hold, a
	// provider that loses every result would be dispatched again at once.
	r.retryAfter(cfg, applyRetryInterval)
	return ctrl.Result{RequeueAfter: applyRetryInterval}, nil
}

// reapplyRequestedMessage is the status message of a config with reason
// ReapplyRequested.
const reapplyRequestedMessage = "a younger VRouterConfig of the target ran on the router; " +
	"this configuration is applied again"

// reasonResultLost is the Applied=False reason for a generation whose
// result was lost on maxLostResults dispatches.
const reasonResultLost = "ResultLost"

// setExecResult writes the result of the exec that just exited into c; now
// is the time of the result.
func setExecResult(c *vrouterv1.VRouterConfig, status *providertypes.ExecStatus, marker string, markerFailed bool,
	now metav1.Time) {
	c.Status.ExecPID = 0
	c.Status.ExecStartedTime = nil
	meta.RemoveStatusCondition(&c.Status.Conditions, vrouterv1.ConditionApplyDeferred)
	// Stamp the condition with status.ObservedGeneration -- the generation
	// this exec was dispatched for in applyConfig -- rather than the current
	// Generation. If the spec changed while the script was running,
	// Generation may already have moved on to a generation that was never
	// actually applied; the exec that just finished only speaks for the
	// generation it was dispatched for.
	// The guest exit code is not the sole success signal. A set-time
	// validation failure prints an error to the output but still lets `commit`
	// exit 0 (the preceding `load` left a committable diff), so the exit code
	// can mask the failure. A failure marker in the output counts as a
	// failure even when ExitCode == 0. Succeeded also rejects a script that a
	// signal ended: it has no exit code, and its output may stop before any
	// failure marker.
	// observedGeneration 0 with a result means that requestReapply ran while
	// this script was in flight: a younger config of the target may run on
	// the router after it, so a success does not show Applied. The config
	// stays Pending with the reason of the request, and the generation check
	// dispatches it again.
	if status.Succeeded() && !markerFailed && c.Status.ObservedGeneration == 0 {
		c.Status.Phase = vrouterv1.PhasePending
		c.Status.LastAppliedTime = &now
		c.Status.Message = reapplyRequestedMessage
		meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
			Type:               vrouterv1.ConditionApplied,
			Status:             metav1.ConditionFalse,
			Reason:             reasonReapplyRequested,
			Message:            c.Status.Message,
			ObservedGeneration: c.Generation,
		})
		return
	}
	if status.Succeeded() && !markerFailed {
		c.Status.Phase = vrouterv1.PhaseApplied
		c.Status.LastAppliedTime = &now
		c.Status.Message = ""
		meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
			Type:               vrouterv1.ConditionApplied,
			Status:             metav1.ConditionTrue,
			Reason:             "ConfigApplied",
			Message:            "Configuration applied successfully.",
			ObservedGeneration: c.Status.ObservedGeneration,
		})
		return
	}
	stderr := providertypes.Truncate(strings.TrimSpace(status.Stderr), providertypes.MaxEmbeddedText)
	reason := "ConfigFailed"
	if why, ok := status.TransferFailure(); ok {
		reason = reasonTransferFailed
		c.Status.Message = statusMessage(fmt.Sprintf("apply transfer failed: %s; the apply script did not run; %s stderr=%s",
			why, status.ExitText(), stderr))
	} else if markerFailed && status.Succeeded() {
		c.Status.Message = statusMessage(fmt.Sprintf("apply reported failure (%s) despite exitCode=0; stderr=%s",
			marker, stderr))
	} else {
		c.Status.Message = statusMessage(fmt.Sprintf("%s stderr=%s", status.ExitText(), stderr))
	}
	c.Status.Phase = vrouterv1.PhaseFailed
	meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
		Type:               vrouterv1.ConditionApplied,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            c.Status.Message,
		ObservedGeneration: c.Status.ObservedGeneration,
	})
}

// factRetry bounds how long recordFact retries after a conflict: about one
// second in total. The informer cache normally catches up in milliseconds.
var factRetry = wait.Backoff{Duration: 10 * time.Millisecond, Factor: 2, Steps: 7}

// recordFact writes a fact that has just happened on the router and cannot
// be observed again: a dispatched script and its pid, or an exec result that
// the provider has released. set writes the fact into a copy and reports
// whether the fact still belongs on it; on cfg itself, the copy read in this
// reconcile, it is called with retry false. On a conflict, recordFact reads
// newer copies from the client and writes the fact again with set(newer,
// true), within factRetry. A copy with the resourceVersion that was just
// rejected comes from a cache that has not caught up yet and is skipped. When
// set refuses a newer copy, or the retries run out, the conflict is returned.
func (r *VRouterConfigReconciler) recordFact(ctx context.Context, cfg *vrouterv1.VRouterConfig, write string,
	set func(c *vrouterv1.VRouterConfig, retry bool) bool) error {
	set(cfg, false)
	err := r.Status().Update(ctx, cfg)
	if !apierrors.IsConflict(err) {
		return err
	}
	rejected := cfg.ResourceVersion
	backoff := factRetry
	for attempt := 1; backoff.Steps > 0; attempt++ {
		timer := time.NewTimer(backoff.Step())
		select {
		case <-ctx.Done():
			timer.Stop()
			return asWriteConflict(err, cfg, write)
		case <-timer.C:
		}
		var newer vrouterv1.VRouterConfig
		if getErr := r.Get(ctx, client.ObjectKeyFromObject(cfg), &newer); getErr != nil {
			return getErr
		}
		if newer.ResourceVersion == rejected {
			continue
		}
		if !set(&newer, true) {
			break
		}
		err = r.Status().Update(ctx, &newer)
		if err == nil {
			newer.DeepCopyInto(cfg)
			logf.FromContext(ctx).Info("fact recorded on a newer copy after a write conflict",
				"kind", "VRouterConfig", "object", client.ObjectKeyFromObject(cfg).String(),
				"write", write, "generation", cfg.Generation, "attempts", attempt)
			return nil
		}
		if !apierrors.IsConflict(err) {
			return err
		}
		rejected = newer.ResourceVersion
	}
	return asWriteConflict(err, cfg, write)
}

// reasonApplyBusy is the Applied=False reason while another apply run holds
// the guest lock of the apply script on the router.
const reasonApplyBusy = "ApplyBusy"

// resetApplyBusy handles a dispatch whose script found another apply run on
// the router and exited before it loaded anything. That is not a failed
// configuration: back to Pending, so the generation check dispatches again
// once applyRetryInterval has passed. The provider has released the busy
// result, so it is recorded like any other exec result: a conflict must not
// drop it.
func (r *VRouterConfigReconciler) resetApplyBusy(ctx context.Context, cfg *vrouterv1.VRouterConfig) (ctrl.Result, error) {
	pid := cfg.Status.ExecPID
	if err := r.recordFact(ctx, cfg, "mark Pending after a busy router", func(c *vrouterv1.VRouterConfig, retry bool) bool {
		if retry && c.Status.ExecPID != pid {
			return false
		}
		setApplyBusy(c)
		return true
	}); err != nil {
		return ctrl.Result{}, err
	}
	// The status write queues the config again at once; the hold makes that
	// reconcile wait instead of dispatching into the same busy router.
	r.retryAfter(cfg, applyRetryInterval)
	busy := meta.FindStatusCondition(cfg.Status.Conditions, vrouterv1.ConditionApplyDeferred)
	logf.FromContext(ctx).Info("another apply run holds the router, dispatching again later",
		"pid", pid, "busySince", busy.LastTransitionTime.UTC().Format(time.RFC3339), "retryAfter", applyRetryInterval)
	return ctrl.Result{RequeueAfter: applyRetryInterval}, nil
}

// setApplyBusy writes a busy exec result into c.
func setApplyBusy(c *vrouterv1.VRouterConfig) {
	c.Status.ExecPID = 0
	c.Status.ExecStartedTime = nil
	c.Status.Phase = vrouterv1.PhasePending
	// The ApplyDeferred condition stays True from one busy dispatch to the next,
	// so its lastTransitionTime shows since when the router is busy, and a
	// hung apply run that holds the lock is visible.
	meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
		Type:               vrouterv1.ConditionApplyDeferred,
		Status:             metav1.ConditionTrue,
		Reason:             reasonApplyBusy,
		Message:            "another apply run holds the guest lock on the router",
		ObservedGeneration: c.Status.ObservedGeneration,
	})
	since := meta.FindStatusCondition(c.Status.Conditions, vrouterv1.ConditionApplyDeferred).LastTransitionTime
	c.Status.Message = fmt.Sprintf("another apply run has held the router since %s; generation %d is dispatched again",
		since.UTC().Format(time.RFC3339), c.Generation)
	meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
		Type:               vrouterv1.ConditionApplied,
		Status:             metav1.ConditionFalse,
		Reason:             reasonApplyBusy,
		Message:            c.Status.Message,
		ObservedGeneration: c.Status.ObservedGeneration,
	})
}

const (
	// reasonApplyRejected is the Applied=False reason for an apply that the
	// remote service refused for a cause that a new dispatch does not change.
	reasonApplyRejected = "ApplyRejected"
	// reasonApplyTimeout is the Applied=False reason for an apply that gave
	// no result within execApplyTimeout.
	reasonApplyTimeout = "ApplyTimeout"
	// reasonDaemonUnavailable is the Applied=False and ApplyDeferred reason while
	// the vrouter-daemon or its connection to the agent is not available.
	reasonDaemonUnavailable = "DaemonUnavailable"
	// reasonApplyUnconfirmed is the Applied=False and ApplyDeferred reason for an
	// apply whose outcome is unknown: the router may have applied it.
	reasonApplyUnconfirmed = "ApplyUnconfirmed"
)

// recordExecFact records a fact about the exec in cfg.Status.ExecPID, whose
// result the provider has released: set writes it into a copy that still
// shows this exec.
func (r *VRouterConfigReconciler) recordExecFact(ctx context.Context, cfg *vrouterv1.VRouterConfig, write string,
	set func(c *vrouterv1.VRouterConfig)) error {
	pid := cfg.Status.ExecPID
	return r.recordFact(ctx, cfg, write, func(c *vrouterv1.VRouterConfig, retry bool) bool {
		if retry && c.Status.ExecPID != pid {
			return false
		}
		set(c)
		return true
	})
}

// failExecError fails the generation of the exec in flight with a final
// error from the provider, such as a request the remote service rejects.
// Like any Failed config, it is not dispatched again until a spec change or
// a target reboot.
func (r *VRouterConfigReconciler) failExecError(ctx context.Context, cfg *vrouterv1.VRouterConfig,
	reason string, execErr error) (ctrl.Result, error) {
	logf.FromContext(ctx).Info("apply failed, marking failed", "pid", cfg.Status.ExecPID, "reason", reason, "error", execErr.Error())
	return ctrl.Result{}, r.forgetAfter(cfg, r.recordExecFact(ctx, cfg, "mark Failed on a final apply error", func(c *vrouterv1.VRouterConfig) {
		meta.RemoveStatusCondition(&c.Status.Conditions, vrouterv1.ConditionApplyDeferred)
		c.Status.ExecPID = 0
		c.Status.ExecStartedTime = nil
		c.Status.Phase = vrouterv1.PhaseFailed
		c.Status.Message = statusMessage(execErr.Error())
		meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
			Type:               vrouterv1.ConditionApplied,
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            c.Status.Message,
			ObservedGeneration: c.Status.ObservedGeneration,
		})
	}))
}

// forgetCounts removes the counts of unknown outcomes of the config key.
func (r *VRouterConfigReconciler) forgetCounts(key k8stypes.NamespacedName) {
	r.unconfirmed.forget(key)
	r.lost.forget(key)
	r.recent.forget(key)
}

// forgetAfter removes the counts of unknown outcomes of cfg when writeErr reports
// that the status write of a final outcome succeeded, and returns writeErr.
// A failed write leaves the count: the next reconcile sees the same
// unconfirmed state and must still find the dispatches made so far.
func (r *VRouterConfigReconciler) forgetAfter(cfg *vrouterv1.VRouterConfig, writeErr error) error {
	if writeErr == nil {
		r.forgetCounts(client.ObjectKeyFromObject(cfg))
	}
	return writeErr
}

// retryUnconfirmed handles an apply whose outcome is unknown: the router may
// have applied it. It is dispatched again until maxUnconfirmedDispatches
// dispatches of the generation had no confirmed outcome, then it fails.
func (r *VRouterConfigReconciler) retryUnconfirmed(ctx context.Context, cfg *vrouterv1.VRouterConfig,
	execErr error) (ctrl.Result, error) {
	if r.unconfirmed.add(cfg) < maxUnconfirmedDispatches {
		return r.resetForRetry(ctx, cfg, reasonApplyUnconfirmed, execErr)
	}
	return r.failExecError(ctx, cfg, reasonApplyUnconfirmed, fmt.Errorf(
		"the router may have applied the configuration, but %d dispatches of generation %d got no confirmed result: %w",
		maxUnconfirmedDispatches, dispatchedGeneration(cfg), execErr))
}

// resetForRetry handles an apply to dispatch again: it did not reach the
// router because the vrouter-daemon or its connection was not available, or
// its outcome is unconfirmed. Back to Pending, so the generation check
// dispatches the current generation again after daemonRetryInterval. The
// ApplyDeferred condition keeps the last error and, in its lastTransitionTime,
// since when the dispatches fail, across the dispatches that follow.
func (r *VRouterConfigReconciler) resetForRetry(ctx context.Context, cfg *vrouterv1.VRouterConfig,
	reason string, execErr error) (ctrl.Result, error) {
	logf.FromContext(ctx).Info("apply not confirmed, dispatching again", "pid", cfg.Status.ExecPID, "reason", reason,
		"error", execErr.Error(), "retryAfter", daemonRetryInterval)
	// The hold comes before the write: the provider has released the
	// result, so if the write is lost to a conflict, the next poll finds
	// the result lost and resets with a shorter wait, which this hold
	// outlasts.
	r.retryAfter(cfg, daemonRetryInterval)
	cause := providertypes.Truncate(execErr.Error(), providertypes.MaxEmbeddedText)
	if err := r.recordExecFact(ctx, cfg, "mark Pending for a retry", func(c *vrouterv1.VRouterConfig) {
		c.Status.ExecPID = 0
		c.Status.ExecStartedTime = nil
		c.Status.Phase = vrouterv1.PhasePending
		meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
			Type:               vrouterv1.ConditionApplyDeferred,
			Status:             metav1.ConditionTrue,
			Reason:             reason,
			Message:            cause,
			ObservedGeneration: c.Status.ObservedGeneration,
		})
		since := meta.FindStatusCondition(c.Status.Conditions, vrouterv1.ConditionApplyDeferred).LastTransitionTime
		c.Status.Message = statusMessage(fmt.Sprintf("applies have failed since %s; generation %d is dispatched next; last error: %s",
			since.UTC().Format(time.RFC3339), c.Generation, cause))
		meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
			Type:               vrouterv1.ConditionApplied,
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            c.Status.Message,
			ObservedGeneration: c.Status.ObservedGeneration,
		})
	}); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: daemonRetryInterval}, nil
}

// statusMessage bounds a status.message or condition message, which can carry
// text from the router or a remote server, below the CRD's 32768-character
// condition message limit.
func statusMessage(s string) string {
	return providertypes.Truncate(s, providertypes.MaxStatusMessage)
}

// applyConfig dispatches config execution to the provider. targetRebootTime
// is the reboot time this dispatch handles, from rebootHandledTime (may be
// nil); it is
// stamped into cfg.Status.LastRebootHandledTime at dispatch time — whether
// the apply later succeeds or fails — so a reboot forces at most one
// re-apply attempt instead of re-dispatching on every reconcile.
func (r *VRouterConfigReconciler) applyConfig(ctx context.Context, cfg *vrouterv1.VRouterConfig, prov provider.Provider, targetRebootTime *metav1.Time) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	pid, err := prov.ExecScript(ctx, cfg.Spec.Config, cfg.Spec.Commands, vrouterv1.BoolValue(cfg.Spec.Save, true))
	if errors.Is(err, providertypes.ErrScriptTooLarge) {
		return r.failConfigTooLarge(ctx, cfg, targetRebootTime, err)
	}
	if unreachable, ok := asUnreachable(err); ok {
		return r.waitForEndpoint(ctx, cfg, true, unreachable)
	}
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("exec script: %w", err)
	}
	log.Info("script dispatched", "pid", pid)

	// The record of the dispatch must not be lost: without it the next
	// reconcile dispatches again. When another writer changed the object
	// while ExecScript ran, recordFact writes the record again on a newer
	// copy. A newer copy whose status differs from the copy read here shows
	// that an earlier reconcile already recorded a dispatch: this copy was
	// stale, this script exited on the guest lock or loaded the same
	// configuration again, and the record is dropped, so the status keeps the
	// earlier pid.
	// The reports that this reconcile removed on cfg only are not in a newer
	// copy; they are removed there too before the comparison, and the record
	// removes them.
	before := cfg.Status.DeepCopy()
	readVersion := cfg.ResourceVersion
	dispatched := cfg.Generation
	now := metav1.NewTime(r.now())
	var recordedPID int64
	var recorded *vrouterv1.VRouterConfig
	err = r.recordFact(ctx, cfg, "record dispatch", func(c *vrouterv1.VRouterConfig, retry bool) bool {
		if retry {
			if c.Status.ExecPID != 0 && c.Status.ObservedGeneration == dispatched {
				recordedPID = c.Status.ExecPID
				recorded = c.DeepCopy()
				return false
			}
			removeTargetReport(c)
			removeEndpointReport(c)
			if c.Status.ExecPID != 0 || !equality.Semantic.DeepEqual(c.Status, *before) {
				return false
			}
		}
		setDispatched(c, pid, dispatched, now, targetRebootTime)
		return true
	})
	// A newer copy that records a dispatch of the same generation shows that
	// this reconcile read a stale copy: the earlier handle stays, and it is
	// polled like any exec in flight. That is the expected end of a stale
	// read, not an error. Every other failure of the record is one.
	// cfg takes the newer copy: the earlier record already removed the
	// reports of a wait, so no write may remove them again from the stale
	// copy, which would only be rejected.
	var conflict *writeConflict
	if recordedPID != 0 && errors.As(err, &conflict) {
		log.Info("dispatch not recorded: a newer copy already records a dispatch of this generation",
			"write", "record dispatch", "pid", pid, "recordedPID", recordedPID, "generation", dispatched)
		recorded.DeepCopyInto(cfg)
		return ctrl.Result{RequeueAfter: execPollInterval}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	r.recent.remember(cfg, dispatched, readVersion, pid, now.Time)
	return ctrl.Result{RequeueAfter: execPollInterval}, nil
}

// setDispatched writes the record of a dispatch of generation into c.
func setDispatched(c *vrouterv1.VRouterConfig, pid, generation int64, now metav1.Time, targetRebootTime *metav1.Time) {
	c.Status.ExecPID = pid
	c.Status.ExecStartedTime = &now
	c.Status.ObservedGeneration = generation
	c.Status.Phase = vrouterv1.PhaseApplying
	c.Status.Message = fmt.Sprintf("applying generation %d", generation)
	c.Status.LastRebootHandledTime = targetRebootTime
	// Any previous Applied=True condition describes a generation that is no
	// longer current. Applied=False for the generation dispatched here keeps
	// `kubectl wait --for=condition=Applied` from returning early against
	// the old True condition while the new script runs.
	meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
		Type:               vrouterv1.ConditionApplied,
		Status:             metav1.ConditionFalse,
		Reason:             "Applying",
		Message:            c.Status.Message,
		ObservedGeneration: generation,
	})
}

// reasonTransferFailed is the Applied=False reason for an apply script that
// did not reach the router whole: the start command of the transfer could
// not rebuild it, or the rebuilt script did not match its sha256, so it did
// not run. It is not a fault of the configuration. Like any Failed run it is
// not retried; a spec change or a target reboot dispatches again.
const reasonTransferFailed = "TransferFailed"

// reasonConfigTooLarge is the Applied=False reason for an apply payload that
// passes a size limit of the provider's transport.
const reasonConfigTooLarge = "ConfigTooLarge"

// failConfigTooLarge fails the current generation when the provider refused
// its apply payload as too large before any guest call. Setting
// observedGeneration stops a retry of the same generation, as for any Failed
// config; a spec change or a target reboot dispatches again.
func (r *VRouterConfigReconciler) failConfigTooLarge(ctx context.Context, cfg *vrouterv1.VRouterConfig,
	targetRebootTime *metav1.Time, tooLarge error) (ctrl.Result, error) {
	logf.FromContext(ctx).Info("apply script too large, marking failed", "reason", tooLarge.Error())
	meta.RemoveStatusCondition(&cfg.Status.Conditions, vrouterv1.ConditionApplyDeferred)
	cfg.Status.ExecPID = 0
	cfg.Status.ExecStartedTime = nil
	cfg.Status.ObservedGeneration = cfg.Generation
	cfg.Status.Phase = vrouterv1.PhaseFailed
	cfg.Status.Message = statusMessage(tooLarge.Error())
	cfg.Status.LastRebootHandledTime = targetRebootTime
	meta.SetStatusCondition(&cfg.Status.Conditions, metav1.Condition{
		Type:               vrouterv1.ConditionApplied,
		Status:             metav1.ConditionFalse,
		Reason:             reasonConfigTooLarge,
		Message:            cfg.Status.Message,
		ObservedGeneration: cfg.Generation,
	})
	return ctrl.Result{}, r.forgetAfter(cfg, r.updateStatus(ctx, cfg, "mark Failed on a too large script"))
}

// vmiToVRouterConfigs maps a VirtualMachineInstance change event to VRouterConfig reconcile requests.
func (r *VRouterConfigReconciler) vmiToVRouterConfigs(ctx context.Context, obj client.Object) []reconcile.Request {
	vmiName := obj.GetName()
	vmiNS := obj.GetNamespace()
	var cfgList vrouterv1.VRouterConfigList
	if err := r.List(ctx, &cfgList); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for i := range cfgList.Items {
		cfg := &cfgList.Items[i]
		var target vrouterv1.VRouterTarget
		if err := r.Get(ctx, k8stypes.NamespacedName{Name: cfg.Spec.TargetRef.Name, Namespace: vrouterv1.ResolveNamespace(cfg.Spec.TargetRef, cfg.Namespace)}, &target); err != nil {
			continue
		}
		if localKubeVirtVMIMatches(&target, vmiName, vmiNS) {
			requests = append(requests, reconcile.Request{
				NamespacedName: k8stypes.NamespacedName{
					Namespace: cfg.Namespace,
					Name:      cfg.Name,
				},
			})
		}
	}
	return requests
}

// configsForTarget maps a VRouterTarget change to reconcile requests for the
// VRouterConfigs of its namespace whose targetRef resolves to it. A config
// that names a target of the same name in another namespace is not queued:
// the controller does not act on such a target.
func (r *VRouterConfigReconciler) configsForTarget(ctx context.Context, obj client.Object) []reconcile.Request {
	var cfgList vrouterv1.VRouterConfigList
	if err := r.List(ctx, &cfgList, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	key := client.ObjectKeyFromObject(obj)
	var requests []reconcile.Request
	for i := range cfgList.Items {
		if configTarget(&cfgList.Items[i]) == key {
			requests = append(requests, reconcile.Request{
				NamespacedName: k8stypes.NamespacedName{
					Namespace: cfgList.Items[i].Namespace,
					Name:      cfgList.Items[i].Name,
				},
			})
		}
	}
	return requests
}

// configsOnSameTarget maps a create, delete or retarget of a VRouterConfig to
// the other VRouterConfigs of the same target, whose active config may have
// changed. A retarget is mapped for both the old and the new target.
func (r *VRouterConfigReconciler) configsOnSameTarget(ctx context.Context, obj client.Object) []reconcile.Request {
	configs := configsSharingTarget(ctx, r.Client, obj)
	requests := make([]reconcile.Request, 0, len(configs))
	for i := range configs {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&configs[i])})
	}
	return requests
}

// secretToVRouterConfigs maps a Secret event to the VRouterConfigs whose
// target's provider.kubevirt.kubeconfig references it. A config whose provider
// build failed on a bad kubeconfig then retries without its error backoff.
func (r *VRouterConfigReconciler) secretToVRouterConfigs(ctx context.Context, obj client.Object) []reconcile.Request {
	targets := targetsForKubeconfigSecret(ctx, r.Client, obj)
	if len(targets) > 0 {
		r.kubeconfigs.record(obj, r.now())
	}
	requests := make([]reconcile.Request, 0, len(targets))
	for i := range targets {
		requests = append(requests, r.configsForTarget(ctx, &targets[i])...)
	}
	return requests
}

// SetupWithManager sets up the controller with the Manager.
func (r *VRouterConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&vrouterv1.VRouterConfig{}).
		Watches(&vrouterv1.VRouterConfig{}, handler.EnqueueRequestsFromMapFunc(r.configsOnSameTarget),
			builder.WithPredicates(targetUseChanged)).
		Watches(&vrouterv1.VRouterTarget{}, handler.EnqueueRequestsFromMapFunc(r.configsForTarget)).
		WatchesMetadata(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.secretToVRouterConfigs))
	if !r.SkipVMIWatch {
		b = b.Watches(&kubevirtv1.VirtualMachineInstance{}, handler.EnqueueRequestsFromMapFunc(r.vmiToVRouterConfigs))
	}
	return b.Named("vrouterconfig").Complete(r)
}

// reasonVMNotRunning is the Applied=False reason of a config whose result
// was Applied when the VM of its local KubeVirt target stopped.
const reasonVMNotRunning = "VMNotRunning"

// reasonReapplyRequested is the Applied=False reason of an active config that
// must apply again because a younger config of its target ran on the router.
const reasonReapplyRequested = "ReapplyRequested"

// reasonTargetNotFound is the Applied=False reason of a config whose
// VRouterTarget does not exist.
const reasonTargetNotFound = "TargetNotFound"
