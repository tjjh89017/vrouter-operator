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
	"context"
	"errors"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	kubevirtv1 "kubevirt.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider"
	"github.com/tjjh89017/vrouter-operator/internal/provider/endpoint"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

const vmRunningPollInterval = 60 * time.Second

// pollAfterWriteConflict is the wait before the next poll when the status
// write of a poll conflicts. Every value of that write is read again from
// the VM: the running state, and the boot ID, which the guest keeps for the
// whole boot while the stored ID stays the old one. So the next poll, on a
// newer copy, takes the same decision.
const pollAfterWriteConflict = time.Second

// VRouterTargetReconciler reconciles a VRouterTarget object.
type VRouterTargetReconciler struct {
	client.Client
	Scheme     *runtime.Scheme
	RestConfig *rest.Config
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
	// kubeconfigs holds the versions of the kubeconfig Secret events.
	kubeconfigs kubeconfigEvents
}

func (r *VRouterTargetReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// +kubebuilder:rbac:groups=vrouter.kojuro.date,resources=vroutertargets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=vrouter.kojuro.date,resources=vroutertargets/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=vrouter.kojuro.date,resources=vrouterconfigs,verbs=get;list;watch

func (r *VRouterTargetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var target vrouterv1.VRouterTarget
	if err := r.Get(ctx, req.NamespacedName, &target); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// A refused target is not polled and not requeued: its spec change
	// starts the next reconcile. A clusterRef of another namespace is
	// refused before any provider is built; provider.New refuses a target
	// that names something the operator must not reach (ErrInvalidTarget).
	// The ProxmoxCluster controller also writes the status of a target, so
	// a conflict of the report is a normal event and is decided again soon,
	// as after a conflict of the poll write.
	refusal := clusterRefRefusal(&target)
	// A rotated kubeconfig: wait until the cache that the provider reads the
	// Secret from shows the version of the event, so the clients are not
	// built from the old one.
	if refusal == "" && r.kubeconfigs.behind(ctx, r.Client, &target, r.now()) {
		log.V(1).Info("kubeconfig Secret not yet in the cache, reading it again", "requeueAfter", kubeconfigRecheck)
		return ctrl.Result{RequeueAfter: kubeconfigRecheck}, nil
	}
	var prov provider.Provider
	var buildErr error
	if refusal == "" {
		prov, buildErr = provider.New(ctx, &target, r.Client, provider.Options{
			RestConfig: r.RestConfig, KubeVirtClients: r.KubeVirtClients,
			Endpoints: r.Endpoints, ProxmoxRequestTimeout: r.ProxmoxRequestTimeout,
			// The poll of a target is the probe of its endpoint: the
			// VRouterConfig controller does not probe, so its worker never
			// waits for a dead endpoint.
			EndpointProbes: true,
		})
		if errors.Is(buildErr, providertypes.ErrInvalidTarget) {
			refusal = buildErr.Error()
		}
	}
	refused, err := r.checkReferences(ctx, &target, refusal)
	if apierrors.IsConflict(err) {
		return ctrl.Result{RequeueAfter: pollAfterWriteConflict}, nil
	}
	if refused || err != nil {
		return ctrl.Result{}, err
	}
	if buildErr != nil {
		// Provider config incomplete (e.g. secret not yet available) — retry later.
		log.Error(buildErr, "failed to build provider, will retry")
		return ctrl.Result{RequeueAfter: vmRunningPollInterval}, nil
	}
	return r.poll(ctx, &target, prov)
}

// poll is one poll of a target with a built provider: the VM running state
// and, for a running VM in a remote KubeVirt cluster, the guest boot ID.
func (r *VRouterTargetReconciler) poll(ctx context.Context, target *vrouterv1.VRouterTarget,
	prov provider.Provider) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	running, err := prov.IsVMRunning(ctx)
	if unreachable, ok := asUnreachable(err); ok {
		// The endpoint state logs the outage once; vmRunning keeps its last
		// value, as for any failed poll, and so does a poll that the gate
		// skipped without a request.
		now := time.Now
		if r.Now != nil {
			now = r.Now
		}
		wait := min(endpointWait(unreachable, now()), vmRunningPollInterval)
		log.V(1).Info("endpoint unreachable, polling later", "endpoint", unreachable.Endpoint, "requeueAfter", wait)
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	if err != nil {
		log.Error(err, "failed to check VM running state, will retry")
		return ctrl.Result{RequeueAfter: vmRunningPollInterval}, nil
	}

	changed := false
	if running != target.Status.VMRunning {
		log.Info("VM running state changed", "running", running)
		target.Status.VMRunning = running
		changed = true
	}
	if running {
		previous, previousReboot := target.Status.BootID, target.Status.LastRebootTime
		dispatched := func() (*metav1.Time, error) { return earliestDispatch(ctx, r.Client, target) }
		if observeBoot(ctx, prov, target, dispatched) {
			changed = true
			if target.Status.LastRebootTime != previousReboot {
				log.Info("guest reboot detected", "bootID", target.Status.BootID, "previous", previous,
					"lastRebootTime", target.Status.LastRebootTime)
			} else {
				// A CRD without the bootID field drops the ID on every write,
				// so this line repeats each poll there; debug level keeps it
				// out of the default log.
				log.V(1).Info("guest boot ID recorded", "bootID", target.Status.BootID)
			}
		}
	}

	if changed {
		// A conflict drops the write and polls again soon, see
		// pollAfterWriteConflict. The ProxmoxCluster controller also writes
		// the status of a Proxmox target, so a conflict here is a normal
		// event and is not reported as a reconcile error.
		if err := writeStatus(ctx, r.Client, target, "record VM state and boot ID"); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: pollAfterWriteConflict}, nil
			}
			return ctrl.Result{}, err
		}
		// VRC controller watches VRouterTarget via configsForTarget; the status
		// write above will automatically trigger reconciles for all referencing
		// VRouterConfigs — no explicit enqueue needed here.
	}

	return ctrl.Result{RequeueAfter: vmRunningPollInterval}, nil
}

// checkReferences reports msg, why the controllers do not use target, in
// the Ready condition of target, and returns true for such a target. An
// empty msg removes an earlier report. The status is written only when the
// condition changes.
func (r *VRouterTargetReconciler) checkReferences(ctx context.Context, target *vrouterv1.VRouterTarget,
	msg string) (bool, error) {
	if msg == "" {
		cond := meta.FindStatusCondition(target.Status.Conditions, vrouterv1.ConditionReady)
		if cond == nil || cond.Reason != vrouterv1.ReasonUnresolvedReference {
			return false, nil
		}
		meta.RemoveStatusCondition(&target.Status.Conditions, vrouterv1.ConditionReady)
		return false, writeStatus(ctx, r.Client, target, "remove reference report")
	}
	if !meta.SetStatusCondition(&target.Status.Conditions, metav1.Condition{
		Type:               vrouterv1.ConditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             vrouterv1.ReasonUnresolvedReference,
		Message:            msg,
		ObservedGeneration: target.Generation,
	}) {
		return true, nil
	}
	logf.FromContext(ctx).Info("not polling the target", "reason", msg)
	return true, writeStatus(ctx, r.Client, target, "report a target that is not used")
}

// vmiToVRouterTargets maps a VirtualMachineInstance event to VRouterTarget
// reconcile requests, enabling immediate detection of VM start/stop for KubeVirt.
func (r *VRouterTargetReconciler) vmiToVRouterTargets(ctx context.Context, obj client.Object) []reconcile.Request {
	vmiName := obj.GetName()
	vmiNS := obj.GetNamespace()

	var targetList vrouterv1.VRouterTargetList
	if err := r.List(ctx, &targetList); err != nil {
		return nil
	}

	var requests []reconcile.Request
	for i := range targetList.Items {
		tgt := &targetList.Items[i]
		if localKubeVirtVMIMatches(tgt, vmiName, vmiNS) {
			requests = append(requests, reconcile.Request{
				NamespacedName: k8stypes.NamespacedName{
					Namespace: tgt.Namespace,
					Name:      tgt.Name,
				},
			})
		}
	}
	return requests
}

// secretToVRouterTargets maps a Secret event to the VRouterTargets whose
// provider.kubevirt.kubeconfig references it, so a rotated kubeconfig takes
// effect without waiting for the next poll.
func (r *VRouterTargetReconciler) secretToVRouterTargets(ctx context.Context, obj client.Object) []reconcile.Request {
	targets := targetsForKubeconfigSecret(ctx, r.Client, obj)
	if len(targets) > 0 {
		r.kubeconfigs.record(obj, r.now())
	}
	requests := make([]reconcile.Request, 0, len(targets))
	for _, t := range targets {
		requests = append(requests, reconcile.Request{
			NamespacedName: k8stypes.NamespacedName{Namespace: t.Namespace, Name: t.Name},
		})
	}
	return requests
}

// targetSpecChanged passes the VRouterTarget events that the poll must
// answer: a create and a spec change. A status write, of this controller or
// of the ProxmoxCluster controller, changes no input of the poll; the
// requeue of every poll and the other watches cover the VM itself.
var targetSpecChanged = predicate.GenerationChangedPredicate{}

// SetupWithManager sets up the controller with the Manager.
func (r *VRouterTargetReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&vrouterv1.VRouterTarget{}, builder.WithPredicates(targetSpecChanged)).
		WatchesMetadata(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.secretToVRouterTargets))
	if !r.SkipVMIWatch {
		b = b.Watches(&kubevirtv1.VirtualMachineInstance{}, handler.EnqueueRequestsFromMapFunc(r.vmiToVRouterTargets))
	}
	return b.Named("vroutertarget").Complete(r)
}
