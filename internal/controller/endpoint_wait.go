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
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider/endpoint"
)

// reasonEndpointUnreachable is the Applied=False and ApplyDeferred reason of a
// config whose dispatch waits because the endpoint that reaches its router (a
// Proxmox API, a remote API server, a vrouter-daemon address) does not
// answer.
const reasonEndpointUnreachable = "EndpointUnreachable"

// checkReadyTimeout bounds the readiness check of one reconcile. The check
// is a guest agent ping and two short guest commands, each polled every half
// second until it exits; on a working router it takes a few seconds. The
// polls have no end of their own, so a guest command that never exits would
// hold the reconcile worker for ever. A check that runs out of time is a
// router that is not ready: the config is checked again 10 s later.
const checkReadyTimeout = 60 * time.Second

// minEndpointWait is the shortest requeue of a config that waits for its
// endpoint, so a retry time that has just passed does not requeue at once.
const minEndpointWait = time.Second

// asUnreachable returns the *endpoint.UnreachableError in err, if any.
func asUnreachable(err error) (*endpoint.UnreachableError, bool) {
	var u *endpoint.UnreachableError
	if errors.As(err, &u) {
		return u, true
	}
	return nil, false
}

// endpointWait returns how long to wait before the next call to the endpoint
// of u can be sent.
func endpointWait(u *endpoint.UnreachableError, now time.Time) time.Duration {
	return max(u.RetryAt.Sub(now), minEndpointWait)
}

// waitForEndpoint ends a reconcile whose provider call did not reach its
// endpoint, or was not sent because the endpoint did not answer a recent
// call. It is no decision about the config: an exec in flight keeps its pid,
// its phase and its start time, and its apply timeout is judged only on an
// answer; no retry hold or count changes. A config that would dispatch
// (dispatchDue) is reported as waiting, once per outage of the endpoint. The
// reconcile requeues at the time the endpoint can be called again, with no
// error, so the manager's rate limiter does not back off.
func (r *VRouterConfigReconciler) waitForEndpoint(ctx context.Context, cfg *vrouterv1.VRouterConfig, due bool,
	u *endpoint.UnreachableError) (ctrl.Result, error) {
	wait := endpointWait(u, r.now())
	logf.FromContext(ctx).V(1).Info("endpoint unreachable, waiting", "endpoint", u.Endpoint, "requeueAfter", wait)
	if cfg.Status.ExecPID > 0 || !due {
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	if setEndpointUnreachable(cfg, u) {
		if err := r.updateStatus(ctx, cfg, "mark Pending while the endpoint is unreachable"); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: wait}, nil
}

// setEndpointUnreachable writes into c that its dispatch waits for the
// endpoint of u, in the form of the other waiting dispatches: phase Pending,
// ApplyDeferred=True and Applied=False. The text names the start of the
// outage and not the last error or the retry time, so it changes once per
// outage and not on each reconcile. It reports whether the status changed.
func setEndpointUnreachable(c *vrouterv1.VRouterConfig, u *endpoint.UnreachableError) bool {
	before := c.Status.DeepCopy()
	since := u.Since.UTC().Format(time.RFC3339)
	c.Status.Phase = vrouterv1.PhasePending
	meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
		Type:   vrouterv1.ConditionApplyDeferred,
		Status: metav1.ConditionTrue,
		Reason: reasonEndpointUnreachable,
		Message: fmt.Sprintf("endpoint %s has not answered since %s; calls to it fail at once until it answers a probe",
			u.Endpoint, since),
		ObservedGeneration: c.Generation,
	})
	c.Status.Message = statusMessage(fmt.Sprintf("endpoint %s has not answered since %s; generation %d is dispatched when it answers",
		u.Endpoint, since, c.Generation))
	meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
		Type:               vrouterv1.ConditionApplied,
		Status:             metav1.ConditionFalse,
		Reason:             reasonEndpointUnreachable,
		Message:            c.Status.Message,
		ObservedGeneration: c.Generation,
	})
	return !equality.Semantic.DeepEqual(before, &c.Status)
}

// clearEndpointUnreachable removes the report of setEndpointUnreachable once
// the provider answers again. Phase stays Pending, so the generation check
// dispatches the apply.
func (r *VRouterConfigReconciler) clearEndpointUnreachable(ctx context.Context, cfg *vrouterv1.VRouterConfig) error {
	deferred := meta.FindStatusCondition(cfg.Status.Conditions, vrouterv1.ConditionApplyDeferred)
	if deferred == nil || deferred.Reason != reasonEndpointUnreachable {
		return nil
	}
	meta.RemoveStatusCondition(&cfg.Status.Conditions, vrouterv1.ConditionApplyDeferred)
	if applied := meta.FindStatusCondition(cfg.Status.Conditions, vrouterv1.ConditionApplied); applied != nil &&
		applied.Reason == reasonEndpointUnreachable {
		meta.RemoveStatusCondition(&cfg.Status.Conditions, vrouterv1.ConditionApplied)
	}
	cfg.Status.Message = ""
	return r.updateStatus(ctx, cfg, "remove endpoint unreachable report")
}
