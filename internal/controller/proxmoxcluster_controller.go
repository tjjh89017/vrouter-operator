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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider/endpoint"
	"github.com/tjjh89017/vrouter-operator/internal/provider/proxmox"
)

// ProxmoxClusterReconciler reconciles a ProxmoxCluster object
type ProxmoxClusterReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// Now returns the current time. Tests set it to a simulated clock; nil
	// means time.Now.
	Now func() time.Time
	// Endpoints is the shared state of the endpoints that did not answer;
	// nil sends every call.
	Endpoints *endpoint.Registry
	// ProxmoxRequestTimeout bounds each Proxmox API request; zero means the
	// default of 30 s.
	ProxmoxRequestTimeout time.Duration
}

// guestUptimeTimeout bounds the read of the guest uptime of one VM in a
// sync: an agent exec and the polls of its status. cat /proc/uptime exits
// at once in a working guest; the sync reads one VM after the other, so a
// guest that does not answer must not hold the sync longer than this.
const guestUptimeTimeout = 10 * time.Second

// httpClient returns the Proxmox API client for cluster.
func (r *ProxmoxClusterReconciler) httpClient(cluster *vrouterv1.ProxmoxCluster) *http.Client {
	return proxmox.GatedHTTPClient(cluster.Spec.InsecureSkipTLSVerify, r.Endpoints, r.ProxmoxRequestTimeout)
}

// +kubebuilder:rbac:groups=vrouter.kojuro.date,resources=proxmoxclusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=vrouter.kojuro.date,resources=proxmoxclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=vrouter.kojuro.date,resources=proxmoxclusters/finalizers,verbs=update
// +kubebuilder:rbac:groups=vrouter.kojuro.date,resources=vroutertargets,verbs=get;list;watch
// +kubebuilder:rbac:groups=vrouter.kojuro.date,resources=vroutertargets/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch

func (r *ProxmoxClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var cluster vrouterv1.ProxmoxCluster
	if err := r.Get(ctx, req.NamespacedName, &cluster); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !cluster.DeletionTimestamp.IsZero() {
		return r.onDelete(ctx, req, &cluster)
	}

	if !controllerutil.ContainsFinalizer(&cluster, vrouterv1.FinalizerName) {
		controllerutil.AddFinalizer(&cluster, vrouterv1.FinalizerName)
		if err := writeObject(ctx, r.Client, &cluster, "add finalizer"); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: time.Millisecond}, nil
	}

	return r.onChange(ctx, req, &cluster)
}

// now returns r.Now() when set, else time.Now().
func (r *ProxmoxClusterReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *ProxmoxClusterReconciler) onDelete(ctx context.Context, _ ctrl.Request, cluster *vrouterv1.ProxmoxCluster) (ctrl.Result, error) {
	controllerutil.RemoveFinalizer(cluster, vrouterv1.FinalizerName)
	return ctrl.Result{}, writeObject(ctx, r.Client, cluster, "remove finalizer")
}

// conditionSynced is the condition type that reports the result of the
// last poll of the Proxmox cluster.
const conditionSynced = "Synced"

// syncWait returns how long the next poll must still wait: syncInterval
// after the later of the last attempt and the last successful poll. Every
// status write of a sync, on the cluster or on a target, queues this
// cluster again at once; only this check keeps those reconciles from
// polling Proxmox again. A time more than one interval in the future (a
// clock that was set back) does not hold the poll back.
func syncWait(status *vrouterv1.ProxmoxClusterStatus, syncInterval time.Duration, now time.Time) time.Duration {
	var last time.Time
	for _, t := range []*metav1.Time{status.LastSyncTime, status.LastAttemptTime} {
		if t != nil && t.After(last) {
			last = t.Time
		}
	}
	if last.IsZero() {
		return 0
	}
	elapsed := now.Sub(last)
	if elapsed >= syncInterval || elapsed <= -syncInterval {
		return 0
	}
	return min(syncInterval-elapsed, syncInterval)
}

func (r *ProxmoxClusterReconciler) onChange(ctx context.Context, _ ctrl.Request, cluster *vrouterv1.ProxmoxCluster) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	syncInterval := cluster.Spec.SyncInterval.Duration
	if syncInterval == 0 {
		syncInterval = 60 * time.Second
	}

	if wait := syncWait(&cluster.Status, syncInterval, r.now()); wait > 0 {
		return ctrl.Result{RequeueAfter: wait}, nil
	}

	// Read credentials secret.
	secret := &corev1.Secret{}
	if err := r.Get(ctx, k8stypes.NamespacedName{
		Name:      cluster.Spec.CredentialsRef.Name,
		Namespace: cluster.Namespace,
	}, secret); err != nil {
		err = fmt.Errorf("read credentials secret: %w", err)
		return ctrl.Result{}, errors.Join(err, r.setSyncedCondition(ctx, cluster, metav1.ConditionFalse, "CredentialsNotFound", err.Error()))
	}
	tokenID := strings.TrimSpace(string(secret.Data["api-token-id"]))
	tokenSecret := strings.TrimSpace(string(secret.Data["api-token-secret"]))
	if tokenID == "" || tokenSecret == "" {
		msg := fmt.Sprintf("secret %q must contain api-token-id and api-token-secret keys", cluster.Spec.CredentialsRef.Name)
		return ctrl.Result{}, errors.Join(errors.New(msg), r.setSyncedCondition(ctx, cluster, metav1.ConditionFalse, "InvalidCredentials", msg))
	}

	// Record the attempt before the poll. The write carries the
	// resourceVersion of the cluster copy read in this reconcile, so a
	// reconcile that read a copy from before the last attempt gets a
	// conflict here and does not poll; the reconciles queued by the writes
	// below find the attempt time and wait.
	attempt := metav1.NewTime(r.now()).Rfc3339Copy()
	cluster.Status.LastAttemptTime = &attempt
	if err := writeStatus(ctx, r.Client, cluster, "record sync attempt"); err != nil {
		return ctrl.Result{}, err
	}

	// Query Proxmox cluster resources.
	vmMap, err := r.fetchClusterResources(ctx, cluster, tokenID, tokenSecret)
	if err != nil {
		reason, msg := "FetchFailed", err.Error()
		unreachable, isUnreachable := asUnreachable(err)
		if isUnreachable {
			// The endpoint state logs the outage; the condition names its
			// start and cause and not the last error, so it changes once per
			// outage.
			reason = reasonEndpointUnreachable
			msg = fmt.Sprintf("Proxmox API endpoint %s has not answered since %s (%s); it is tried again at the next sync",
				unreachable.Endpoint, unreachable.Since.UTC().Format(time.RFC3339), unreachable.Cause)
		}
		resultErr := r.recordSyncResult(ctx, cluster, attempt, "record failed sync", metav1.Condition{
			Type:    conditionSynced,
			Status:  metav1.ConditionFalse,
			Reason:  reason,
			Message: statusMessage(msg),
		}, nil)
		// A sync that sent no request, as every endpoint was held, learned
		// nothing about the VMs: the targets keep their state. A request
		// that failed marks them stopped, as it always did.
		var stopErr error
		if isUnreachable && unreachable.Skipped() {
			log.V(1).Info("every Proxmox API endpoint is held, sync skipped", "endpoint", unreachable.Endpoint)
		} else {
			log.Info("Proxmox unreachable, marking all targets as stopped", "reason", err.Error())
			stopErr = r.markTargetsStopped(ctx, cluster)
		}
		if err := errors.Join(resultErr, stopErr); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: syncInterval}, nil
	}

	// List matching VRouterTargets and update their status.
	var targetList vrouterv1.VRouterTargetList
	if err := r.List(ctx, &targetList, client.InNamespace(cluster.Namespace)); err != nil {
		return ctrl.Result{}, fmt.Errorf("list VRouterTargets: %w", err)
	}

	threshold := 1.5 * syncInterval.Seconds()
	now := metav1.NewTime(r.now())

	// A write conflict on one target does not stop the others; the errors
	// are returned together after every target is written.
	var targetErrs []error
	for i := range targetList.Items {
		t := &targetList.Items[i]
		if !targetOfCluster(t, cluster) {
			continue
		}
		vmid := t.Spec.Provider.Proxmox.VMID

		// info is the zero value (node == "") when the VMID is absent from
		// the freshly fetched resource list, e.g. the VM was destroyed. found
		// distinguishes that case from an actual match, since reboot
		// detection below only makes sense for a VM that is currently listed.
		info, found := vmMap[vmid]

		// Clear a stale node instead of leaving it when the VM
		// is no longer reported by /cluster/resources. A stale node can make
		// the provider's cached-node fallback (resolveNode) target the wrong
		// host if the VMID is later reused on a different node.
		result := targetSyncResult{node: desiredProxmoxNode(vmMap, vmid)}

		if found {
			// Reboot detection via Proxmox-level uptime (detects hard restart only).
			// now (captured once above, outside this loop) is used as the
			// observation timestamp for info.uptime: safe today because
			// fetchClusterResources is a single fast REST call shared by every
			// target in this loop, unlike the guest-uptime path below, which
			// polls per-target for up to 10s and therefore takes its own fresh
			// timestamp right after the measurement. If this fetch ever becomes
			// slow, or per-target, capture a fresh timestamp here the same way.
			if info.uptime > 0 && info.uptime <= threshold {
				result.boots = append(result.boots, bootObservation{at: now.Time, uptime: secondsToDuration(info.uptime)})
			}
			// Reboot detection via guest OS uptime through QGA (detects soft reboot too).
			if vrouterv1.BoolValue(cluster.Spec.CheckGuestUptime, true) && info.node != "" {
				guestUptime, err := r.fetchGuestUptime(ctx, cluster, info.node, vmid, tokenID, tokenSecret)
				// fetchGuestUptime polls exec-status for up to 10s (well above
				// rebootTimeTolerance), so the loop-level `now` captured before
				// this call is not a reliable stand-in for "the moment
				// guestUptime was measured". Using it would derive a bootTime
				// that drifts by however long this particular poll happened to
				// take, sync to sync — easily exceeding rebootTimeTolerance and
				// causing the same reboot to be re-stamped on consecutive syncs,
				// exactly what nextRebootTime's tolerance window exists to
				// prevent. Take a fresh timestamp right after the measurement
				// instead.
				guestNow := r.now()
				switch {
				case errors.Is(err, endpoint.ErrUnreachable):
					log.V(1).Info("fetch guest uptime skipped", "target", t.Name, "reason", err.Error())
				case err != nil:
					log.Info("fetch guest uptime skipped", "target", t.Name, "reason", err.Error())
				case guestUptime > 0 && guestUptime <= threshold:
					result.boots = append(result.boots, bootObservation{at: guestNow, uptime: secondsToDuration(guestUptime)})
				}
			}
		}

		if err := r.recordTargetSync(ctx, cluster, t, result); err != nil {
			targetErrs = append(targetErrs, err)
		}
	}

	// Update cluster status.
	resultErr := r.recordSyncResult(ctx, cluster, attempt, "record sync result", metav1.Condition{
		Type:    conditionSynced,
		Status:  metav1.ConditionTrue,
		Reason:  "SyncSucceeded",
		Message: "Cluster resources polled successfully.",
	}, &now)
	if err := errors.Join(append(targetErrs, resultErr)...); err != nil {
		return ctrl.Result{}, err
	}

	log.Info("sync complete", "vms", len(vmMap))
	return ctrl.Result{RequeueAfter: syncInterval}, nil
}

// targetOfCluster reports whether t is a Proxmox target of cluster.
func targetOfCluster(t *vrouterv1.VRouterTarget, cluster *vrouterv1.ProxmoxCluster) bool {
	if t.Spec.Provider.Type != vrouterv1.ProviderProxmox || t.Spec.Provider.Proxmox == nil {
		return false
	}
	ref := t.Spec.Provider.Proxmox.ClusterRef
	refNS := ref.Namespace
	if refNS == "" {
		refNS = t.Namespace
	}
	return refNS == cluster.Namespace && ref.Name == cluster.Name
}

// bootObservation is a low uptime seen by a sync: at is when it was read.
type bootObservation struct {
	at     time.Time
	uptime time.Duration
}

// targetSyncResult is what one sync found for one target.
type targetSyncResult struct {
	node  string
	boots []bootObservation
}

// apply writes the result into the status of t and reports whether the
// status changed.
func (res targetSyncResult) apply(t *vrouterv1.VRouterTarget) bool {
	changed := false
	if t.Status.ProxmoxNode != res.node {
		t.Status.ProxmoxNode = res.node
		changed = true
	}
	for _, b := range res.boots {
		if rt := nextRebootTime(b.at, b.uptime, t.Status.LastRebootTime); rt != nil {
			t.Status.LastRebootTime = rt
			changed = true
		}
	}
	return changed
}

// recordTargetSync writes the node and the reboot time found by this sync
// into the status of t. They are facts: a reboot is seen only while the
// uptime is low, and the next poll of the cluster is a full sync interval
// away. The VRouterTarget controller writes vmRunning into the same status,
// so on a conflict the result is written again on a newer copy of t, as
// long as that copy is still the same VM of this cluster. A reboot that the
// newer copy already holds is not written again.
func (r *ProxmoxClusterReconciler) recordTargetSync(ctx context.Context, cluster *vrouterv1.ProxmoxCluster,
	t *vrouterv1.VRouterTarget, res targetSyncResult) error {
	if !res.apply(t.DeepCopy()) {
		return nil
	}
	vmid := t.Spec.Provider.Proxmox.VMID
	err := writeStatusFact(ctx, r.Client, t, "record Proxmox node and reboot time", func(c *vrouterv1.VRouterTarget, retry bool) bool {
		if retry && (!targetOfCluster(c, cluster) || c.Spec.Provider.Proxmox.VMID != vmid) {
			return false
		}
		res.apply(c)
		return true
	})
	return client.IgnoreNotFound(err)
}

// recordSyncResult writes the Synced condition, and on success the time of
// the poll, into the cluster status. The result of a poll is a fact: the
// next poll is a full sync interval away. On a conflict it is written again
// on a newer copy, as long as no later attempt has started.
func (r *ProxmoxClusterReconciler) recordSyncResult(ctx context.Context, cluster *vrouterv1.ProxmoxCluster,
	attempt metav1.Time, write string, synced metav1.Condition, syncTime *metav1.Time) error {
	return writeStatusFact(ctx, r.Client, cluster, write, func(c *vrouterv1.ProxmoxCluster, retry bool) bool {
		if retry && (c.Status.LastAttemptTime == nil || !c.Status.LastAttemptTime.Equal(&attempt)) {
			return false
		}
		if syncTime != nil {
			c.Status.LastSyncTime = syncTime
		}
		meta.SetStatusCondition(&c.Status.Conditions, synced)
		return true
	})
}

type vmInfo struct {
	node   string
	uptime float64
}

// desiredProxmoxNode returns the node a VRouterTarget's status.proxmoxNode
// should be set to, given the cluster resources fetched in this sync and the
// target's VMID. If vmid is not present in vmMap (the VM was destroyed, not
// yet created, or moved away), it returns "" so any previously cached node
// is cleared rather than left stale.
func desiredProxmoxNode(vmMap map[int]vmInfo, vmid int) string {
	return vmMap[vmid].node
}

// rebootTimeTolerance absorbs uptime second-granularity jitter and small
// clock/scheduling skew between syncs so that a later sync observed within
// the SAME reboot's low-uptime window is not mistaken for a new reboot.
const rebootTimeTolerance = 5 * time.Second

// secondsToDuration converts a Proxmox/guest uptime value, reported in
// fractional seconds, to a time.Duration.
func secondsToDuration(seconds float64) time.Duration {
	return time.Duration(seconds * float64(time.Second))
}

// nextRebootTime decides whether a freshly observed low uptime represents a
// genuinely new reboot and, if so, what value status.LastRebootTime should
// be updated to.
//
// now is the time the uptime was observed, uptime is the reported guest/
// Proxmox uptime at that moment, and current is the target's currently
// stored LastRebootTime (nil if never set). The reboot instant is derived as
// bootTime = now - uptime rather than stamped as `now`, so repeated syncs
// during the same reboot's low-uptime window derive (approximately) the same
// bootTime instead of drifting forward on every sync.
//
// It returns nil ("no update needed") when current is already within
// rebootTimeTolerance of the derived bootTime, i.e. this observation is
// still part of the same reboot as the one already recorded. Otherwise it
// returns a *metav1.Time set to the derived bootTime: either because no
// reboot was recorded yet (current == nil), or because bootTime is more than
// rebootTimeTolerance newer than current, indicating a genuinely new reboot
// happened.
func nextRebootTime(now time.Time, uptime time.Duration, current *metav1.Time) *metav1.Time {
	bootTime := now.Add(-uptime)
	if current != nil && bootTime.Sub(current.Time) <= rebootTimeTolerance {
		return nil
	}
	t := metav1.NewTime(bootTime)
	return &t
}

// fetchClusterResources calls /api2/json/cluster/resources?type=vm and returns a map of VMID → vmInfo.
func (r *ProxmoxClusterReconciler) fetchClusterResources(ctx context.Context, cluster *vrouterv1.ProxmoxCluster, tokenID, tokenSecret string) (map[int]vmInfo, error) {
	httpClient := r.httpClient(cluster)
	authHeader := fmt.Sprintf("PVEAPIToken=%s=%s", tokenID, tokenSecret)

	var errs []error
	for _, ep := range cluster.Spec.Endpoints {
		ep = strings.TrimRight(ep, "/")
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep+"/api2/json/cluster/resources?type=vm", nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", authHeader)

		resp, err := httpClient.Do(req)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			errs = append(errs, fmt.Errorf("HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(body)))
			continue
		}

		var result struct {
			Data []struct {
				VMID   int     `json:"vmid"`
				Node   string  `json:"node"`
				Uptime float64 `json:"uptime"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &result); err != nil {
			return nil, fmt.Errorf("cluster resources decode: %w", err)
		}
		m := make(map[int]vmInfo, len(result.Data))
		for _, vm := range result.Data {
			m[vm.VMID] = vmInfo{node: vm.Node, uptime: vm.Uptime}
		}
		return m, nil
	}
	return nil, fmt.Errorf("all endpoints failed: %w", endpoint.Combine(errs))
}

// fetchGuestUptime queries the guest OS uptime (seconds) via QEMU Guest Agent
// by reading /proc/uptime inside the VM. Returns 0 on any error.
func (r *ProxmoxClusterReconciler) fetchGuestUptime(ctx context.Context, cluster *vrouterv1.ProxmoxCluster, node string, vmid int, tokenID, tokenSecret string) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, guestUptimeTimeout)
	defer cancel()
	httpClient := r.httpClient(cluster)
	authHeader := fmt.Sprintf("PVEAPIToken=%s=%s", tokenID, tokenSecret)

	// Start async exec: cat /proc/uptime
	execPath := fmt.Sprintf("/api2/json/nodes/%s/qemu/%d/agent/exec", node, vmid)
	payload, _ := json.Marshal(map[string]any{"command": []string{"cat", "/proc/uptime"}})

	var pid int64
	var errs []error
	started := false
	for _, ep := range cluster.Spec.Endpoints {
		ep = strings.TrimRight(ep, "/")
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep+execPath, bytes.NewReader(payload))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Authorization", authHeader)
		req.Header.Set("Content-Type", "application/json")
		// The command only reads, so it may run again.
		proxmox.MarkRepeatable(req)
		resp, err := httpClient.Do(req)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			errs = append(errs, fmt.Errorf("HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(body)))
			continue
		}
		var execResult struct {
			Data struct {
				PID int64 `json:"pid"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &execResult); err != nil {
			return 0, fmt.Errorf("guest exec decode: %w", err)
		}
		pid = execResult.Data.PID
		started = true
		break
	}
	if !started {
		return 0, fmt.Errorf("all endpoints failed: %w", endpoint.Combine(errs))
	}

	// Poll exec-status until exited.
	statusPath := fmt.Sprintf("/api2/json/nodes/%s/qemu/%d/agent/exec-status?pid=%d", node, vmid, pid)
	for {
		unreachable := 0
		for _, ep := range cluster.Spec.Endpoints {
			ep = strings.TrimRight(ep, "/")
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep+statusPath, nil)
			if err != nil {
				return 0, err
			}
			req.Header.Set("Authorization", authHeader)
			resp, err := httpClient.Do(req)
			if errors.Is(err, endpoint.ErrUnreachable) {
				unreachable++
				if unreachable == len(cluster.Spec.Endpoints) {
					return 0, fmt.Errorf("all endpoints failed: %w", err)
				}
				continue
			}
			if err != nil {
				continue
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				continue
			}
			var statusResult struct {
				Data struct {
					Exited  int    `json:"exited"`
					OutData string `json:"out-data"`
				} `json:"data"`
			}
			if err := json.Unmarshal(body, &statusResult); err != nil {
				return 0, fmt.Errorf("guest exec-status decode: %w", err)
			}
			if statusResult.Data.Exited == 0 {
				break // not yet done, try again
			}
			// /proc/uptime format: "12345.67 23456.78"
			var uptime float64
			_, _ = fmt.Sscanf(statusResult.Data.OutData, "%f", &uptime)
			return uptime, nil
		}
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("timeout waiting for guest uptime exec: %w", ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// markTargetsStopped sets VMRunning=false on all VRouterTargets referencing
// this cluster. This is not a fact to keep: on a conflict the newer copy can
// hold a newer state from the VRouterTarget controller, which asks the VM
// itself, so the write is dropped, and the next sync decides again. A
// conflict on one target does not stop the others.
func (r *ProxmoxClusterReconciler) markTargetsStopped(ctx context.Context, cluster *vrouterv1.ProxmoxCluster) error {
	var targetList vrouterv1.VRouterTargetList
	if err := r.List(ctx, &targetList, client.InNamespace(cluster.Namespace)); err != nil {
		return fmt.Errorf("list VRouterTargets to mark them stopped: %w", err)
	}
	var errs []error
	for i := range targetList.Items {
		t := &targetList.Items[i]
		if !targetOfCluster(t, cluster) || !t.Status.VMRunning {
			continue
		}
		t.Status.VMRunning = false
		if err := writeStatus(ctx, r.Client, t, "mark VM stopped after a failed sync"); client.IgnoreNotFound(err) != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// setSyncedCondition writes a Synced condition into the cluster status when
// it differs from the one there. It is used before any poll, so the
// condition is decided again on the next reconcile and a conflict drops it.
func (r *ProxmoxClusterReconciler) setSyncedCondition(ctx context.Context, cluster *vrouterv1.ProxmoxCluster, status metav1.ConditionStatus, reason, msg string) error {
	if !meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
		Type:    conditionSynced,
		Status:  status,
		Reason:  reason,
		Message: statusMessage(msg),
	}) {
		return nil
	}
	return writeStatus(ctx, r.Client, cluster, "set Synced "+string(status)+" "+reason)
}

// clusterForTarget maps a VRouterTarget event to the ProxmoxCluster it
// references. A reference to another namespace is not used (see
// clusterRefRefusal) and maps to nothing.
func (r *ProxmoxClusterReconciler) clusterForTarget(ctx context.Context, obj client.Object) []reconcile.Request {
	target, ok := obj.(*vrouterv1.VRouterTarget)
	if !ok {
		return nil
	}
	if target.Spec.Provider.Type != vrouterv1.ProviderProxmox || target.Spec.Provider.Proxmox == nil ||
		clusterRefRefusal(target) != "" {
		return nil
	}
	return []reconcile.Request{{
		NamespacedName: k8stypes.NamespacedName{Name: target.Spec.Provider.Proxmox.ClusterRef.Name, Namespace: target.Namespace},
	}}
}

// SetupWithManager sets up the controller with the Manager.
func (r *ProxmoxClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&vrouterv1.ProxmoxCluster{}).
		Watches(&vrouterv1.VRouterTarget{}, handler.EnqueueRequestsFromMapFunc(r.clusterForTarget)).
		Named("proxmoxcluster").
		Complete(r)
}
