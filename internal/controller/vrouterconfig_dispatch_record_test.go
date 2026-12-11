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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider/endpoint"
)

// eventViewCache serves the VRouterConfig as the informer cache has it when
// the work queue starts the next reconcile: the copy of one chosen event. A
// status write that gets a conflict lets the cache catch up.
type eventViewCache struct {
	mu     sync.Mutex
	view   *vrouterv1.VRouterConfig
	writes []*vrouterv1.VRouterConfig
}

func (e *eventViewCache) client(api client.WithWatch) client.Client {
	return interceptor.NewClient(api, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption) error {
			e.mu.Lock()
			v := e.view
			e.mu.Unlock()
			if cfg, ok := obj.(*vrouterv1.VRouterConfig); ok && v != nil {
				v.DeepCopyInto(cfg)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object,
			opts ...client.SubResourceUpdateOption) error {
			err := c.SubResource(sub).Update(ctx, obj, opts...)
			e.mu.Lock()
			defer e.mu.Unlock()
			if apierrors.IsConflict(err) {
				e.view = nil
				return err
			}
			if err == nil {
				if cfg, ok := obj.(*vrouterv1.VRouterConfig); ok {
					e.writes = append(e.writes, cfg.DeepCopy())
				}
			}
			return err
		},
	})
}

// staleDispatchRun reconciles a Pending config twice, the way the work queue
// does after a recovery: reconcile A reads a fresh copy and dispatches;
// reconcile B is queued by the first status write of A and reads that copy
// from the cache. It returns the fake router, the error of B and the writes
// of A.
func staleDispatchRun(t *testing.T, cfg *vrouterv1.VRouterConfig) (pve *scriptCountingProxmox, writesA int, errB error) {
	t.Helper()
	pve = &scriptCountingProxmox{}
	srv := httptest.NewServer(pve)
	t.Cleanup(srv.Close)
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = vrouterv1.AddToScheme(scheme)
	api := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&vrouterv1.VRouterConfig{}).
		WithObjects(append([]client.Object{cfg}, proxmoxTargetObjects(srv.URL)...)...).Build()
	ev := &eventViewCache{}
	r := &VRouterConfigReconciler{Client: ev.client(api), Scheme: scheme}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cfg)}

	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatalf("reconcile A: %v", err)
	}
	ev.mu.Lock()
	writesA = len(ev.writes)
	ev.view = ev.writes[0].DeepCopy()
	ev.mu.Unlock()

	_, errB = r.Reconcile(t.Context(), req)
	ev.mu.Lock()
	ev.view = nil
	ev.mu.Unlock()
	for i := 0; i < 5; i++ {
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatalf("reconcile after B: %v", err)
		}
	}
	if got := readC1(t, api); got.Status.Phase != vrouterv1.PhaseApplied {
		t.Fatalf("final phase %q, want Applied", got.Status.Phase)
	}
	return pve, writesA, errB
}

// A reconcile that dispatches writes the status once, with the record of the
// dispatch, also when it removes a report of an earlier wait. A separate
// earlier write would queue a second reconcile that reads the copy without
// the dispatch record and dispatches again.
func TestDispatch_ReportRemovalIsPartOfTheDispatchRecord(t *testing.T) {
	cases := map[string]func(*vrouterv1.VRouterConfig){
		"endpoint unreachable": func(c *vrouterv1.VRouterConfig) {
			setEndpointUnreachable(c, &endpoint.UnreachableError{
				Endpoint: "https://silent:8006", Since: time.Now().Add(-15 * time.Second), Cause: "no connection within 10s",
			})
		},
		"target not found": func(c *vrouterv1.VRouterConfig) {
			c.Status.Message = "VRouterTarget default/r1 does not exist"
			meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{Type: vrouterv1.ConditionApplied,
				Status: metav1.ConditionFalse, Reason: reasonTargetNotFound, Message: c.Status.Message,
				ObservedGeneration: c.Generation})
		},
	}
	for name, report := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := pendingConfig()
			report(cfg)
			pve, writesA, errB := staleDispatchRun(t, cfg)
			pve.mu.Lock()
			busy := len(pve.busyPIDs)
			pve.mu.Unlock()
			if errB != nil || pve.runs() != 1 || busy != 0 {
				t.Fatalf("reconcile B = %v; loads %d, busy runs %d; want no error, one dispatch", errB, pve.runs(), busy)
			}
			if writesA != 1 {
				t.Fatalf("reconcile A wrote the status %d times before its result, want 1", writesA)
			}
		})
	}
}

// scriptFailingProxmox answers like scriptCountingProxmox but refuses the
// start of the apply script with an error answer.
type scriptFailingProxmox struct{ scriptCountingProxmox }

func (f *scriptFailingProxmox) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/agent/exec") {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "/bin/vbash") {
			http.Error(w, "agent error", http.StatusInternalServerError)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	f.scriptCountingProxmox.ServeHTTP(w, r)
}

// reconcileOnce runs one Reconcile of a config against a Proxmox API served
// by h, with the ProxmoxCluster present when withCluster is true. It returns
// the config after the reconcile and the number of its status writes.
func reconcileOnce(t *testing.T, cfg *vrouterv1.VRouterConfig, h http.Handler, withCluster bool) (*vrouterv1.VRouterConfig, int) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = vrouterv1.AddToScheme(scheme)
	objs := []client.Object{cfg}
	for _, o := range proxmoxTargetObjects(srv.URL) {
		if _, isCluster := o.(*vrouterv1.ProxmoxCluster); isCluster && !withCluster {
			continue
		}
		objs = append(objs, o)
	}
	api := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&vrouterv1.VRouterConfig{}).
		WithObjects(objs...).Build()
	writes := 0
	r := &VRouterConfigReconciler{Scheme: scheme, Client: interceptor.NewClient(api, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object,
			opts ...client.SubResourceUpdateOption) error {
			writes++
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})}
	_, _ = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cfg)})
	return readC1(t, api), writes
}

// A reconcile that does not dispatch still writes the removal of a report of
// an earlier wait, once: after a failed readiness check, a failed start of
// the script, and a provider that cannot be built.
func TestNoDispatch_ReportRemovalIsWritten(t *testing.T) {
	endpointReport := func(c *vrouterv1.VRouterConfig) {
		setEndpointUnreachable(c, &endpoint.UnreachableError{
			Endpoint: "https://silent:8006", Since: time.Now().Add(-15 * time.Second), Cause: "no connection within 10s",
		})
	}
	targetReport := func(c *vrouterv1.VRouterConfig) {
		c.Status.Message = "VRouterTarget default/r1 does not exist"
		meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{Type: vrouterv1.ConditionApplied,
			Status: metav1.ConditionFalse, Reason: reasonTargetNotFound, Message: c.Status.Message,
			ObservedGeneration: c.Generation})
	}
	cases := []struct {
		name        string
		report      func(*vrouterv1.VRouterConfig)
		handler     http.Handler
		withCluster bool
	}{
		{"endpoint report, router not ready", endpointReport, notReadyProxmox{}, true},
		{"endpoint report, script start fails", endpointReport, &scriptFailingProxmox{}, true},
		{"target report, router not ready", targetReport, notReadyProxmox{}, true},
		{"target report, script start fails", targetReport, &scriptFailingProxmox{}, true},
		{"target report, provider not built", targetReport, &scriptCountingProxmox{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := pendingConfig()
			tc.report(cfg)
			got, writes := reconcileOnce(t, cfg, tc.handler, tc.withCluster)
			if writes != 1 {
				t.Fatalf("%d status writes, want 1", writes)
			}
			if hasEndpointReport(got) || hasTargetReport(got) || got.Status.Message != "" {
				t.Fatalf("status %+v still carries a report", got.Status)
			}
		})
	}
}

// labelingProvider changes the labels of the config while its script starts,
// as another writer can, so the write that records the dispatch gets a
// conflict and is made again on a newer copy.
type labelingProvider struct {
	staticPidProvider
	t  *testing.T
	cl client.Client
}

func (p labelingProvider) ExecScript(ctx context.Context, config, commands string, save bool) (int64, error) {
	cfg := fetchConfig(p.t, p.cl, "c1")
	cfg.Labels = map[string]string{"changed": "while-dispatching"}
	if err := p.cl.Update(ctx, cfg); err != nil {
		p.t.Fatalf("label update: %v", err)
	}
	return p.staticPidProvider.ExecScript(ctx, config, commands, save)
}

// The newer copy that a dispatch record is written on after a conflict still
// has the report that this reconcile removed without a write. The record is
// still written there, and it removes the report.
func TestDispatchRecord_NewerCopyWithRemovedReport(t *testing.T) {
	cases := map[string]struct {
		report func(*vrouterv1.VRouterConfig)
		has    func(*vrouterv1.VRouterConfig) bool
	}{
		"endpoint report": {
			report: func(c *vrouterv1.VRouterConfig) {
				setEndpointUnreachable(c, &endpoint.UnreachableError{
					Endpoint: "https://silent:8006", Since: time.Now().Add(-15 * time.Second), Cause: "no connection within 10s",
				})
			},
			has: hasEndpointReport,
		},
		"target report": {
			report: func(c *vrouterv1.VRouterConfig) {
				meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
					Type: vrouterv1.ConditionApplied, Status: metav1.ConditionFalse,
					Reason: reasonTargetNotFound, Message: "VRouterTarget r1 not found",
				})
			},
			has: hasTargetReport,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := pendingConfig()
			tc.report(cfg)
			r, cl := newFakeReconciler(t, cfg)
			cur := fetchConfig(t, cl, "c1")
			// onChange removes a target report in memory before the dispatch.
			removeTargetReport(cur)
			prov := labelingProvider{staticPidProvider: staticPidProvider{pid: 77}, t: t, cl: cl}
			if _, err := r.checkReadyAndDispatch(t.Context(), cur, prov, &vrouterv1.VRouterTarget{}); err != nil {
				t.Fatalf("checkReadyAndDispatch: %v", err)
			}
			got := fetchConfig(t, cl, "c1")
			if got.Status.ExecPID != 77 || tc.has(got) || got.Status.Phase != vrouterv1.PhaseApplying {
				t.Fatalf("status %+v, want the dispatch of pid 77 recorded and the report removed", got.Status)
			}
		})
	}
}

// A refused dispatch record on a stale copy that still carries the report of
// an endpoint wait: the earlier record removed that report, so no further
// write is made, and the reconcile ends without an error.
func TestDispatchRecord_RefusedWithEndpointReportOnStaleCopy(t *testing.T) {
	cfg := pendingConfig()
	setEndpointUnreachable(cfg, &endpoint.UnreachableError{
		Endpoint: "https://silent:8006", Since: time.Now().Add(-15 * time.Second), Cause: "no connection within 10s",
	})
	res, got, firstPID, err := staleSecondDispatch(t.Context(), t, cfg, false)
	if err != nil || res.RequeueAfter != execPollInterval {
		t.Fatalf("second reconcile = %+v, %v; want no error and a poll after %s", res, err, execPollInterval)
	}
	if got.Status.ExecPID != firstPID || hasEndpointReport(got) {
		t.Fatalf("status %+v, want the first handle %d and no endpoint report", got.Status, firstPID)
	}
}

// staleSecondDispatch reconciles a Pending config once, then once more from
// the copy that was read before the first dispatch, as a cache that has not
// caught up serves it. sticky keeps that copy in the cache after the
// conflict, so the newer copy never arrives.
func staleSecondDispatch(ctx context.Context, t *testing.T, cfg *vrouterv1.VRouterConfig,
	sticky bool) (res ctrl.Result, got *vrouterv1.VRouterConfig, firstPID int64, err error) {
	t.Helper()
	pve := &scriptCountingProxmox{}
	srv := httptest.NewServer(pve)
	t.Cleanup(srv.Close)
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = vrouterv1.AddToScheme(scheme)
	api := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&vrouterv1.VRouterConfig{}).
		WithObjects(append([]client.Object{cfg}, proxmoxTargetObjects(srv.URL)...)...).Build()
	ev := &eventViewCache{}
	r := &VRouterConfigReconciler{Client: ev.client(api), Scheme: scheme}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cfg)}
	before := readC1(t, api)
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatalf("reconcile A: %v", err)
	}
	firstPID = readC1(t, api).Status.ExecPID
	ev.mu.Lock()
	ev.view = before
	ev.mu.Unlock()
	// A second process, such as a new leader, has no memory of the first
	// dispatch; only the record of that dispatch guards against a second.
	r = &VRouterConfigReconciler{Client: ev.client(api), Scheme: scheme}
	if sticky {
		r.Client = interceptor.NewClient(ev.client(api).(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
				opts ...client.GetOption) error {
				if out, ok := obj.(*vrouterv1.VRouterConfig); ok {
					before.DeepCopyInto(out)
					return nil
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
	}
	res, err = r.Reconcile(ctx, req)
	return res, readC1(t, api), firstPID, err
}

// A dispatch whose record is refused because a newer copy already records a
// dispatch of the same generation is not an error: the first handle stays,
// and the config is polled after the exec poll interval.
func TestDispatchRecord_RefusedByEarlierDispatchIsNoError(t *testing.T) {
	logs := &logRecorder{}
	res, got, firstPID, err := staleSecondDispatch(logf.IntoContext(t.Context(), logs.logger()), t, pendingConfig(), false)
	if err != nil || res.RequeueAfter != execPollInterval {
		t.Fatalf("second reconcile = %+v, %v; want no error and a poll after %s", res, err, execPollInterval)
	}
	if got.Status.ExecPID != firstPID {
		t.Fatalf("execPID %d, want the first handle %d", got.Status.ExecPID, firstPID)
	}
	// The fake router gives every guest command a pid, so the pid of the
	// second script is not known here; the line names the first one.
	line := fmt.Sprintf(`"recordedPID"=%d "generation"=1`, firstPID)
	if n := logs.count(line); n != 1 {
		t.Fatalf("%d log lines with %s, want 1; logs: %q", n, line, logs.msgs)
	}
}

// When the newer copy does not arrive within the retry budget, the record of
// the dispatch is lost, and that stays an error.
func TestDispatchRecord_RetryBudgetEndedIsError(t *testing.T) {
	saved := factRetry
	factRetry.Steps = 2
	t.Cleanup(func() { factRetry = saved })
	_, got, firstPID, err := staleSecondDispatch(t.Context(), t, pendingConfig(), true)
	if err == nil || !apierrors.IsConflict(err) {
		t.Fatalf("second reconcile error %v, want the conflict of the record", err)
	}
	if got.Status.ExecPID != firstPID {
		t.Fatalf("execPID %d, want the first handle %d", got.Status.ExecPID, firstPID)
	}
}

// A newer copy that records a dispatch of another generation does not show
// that this dispatch was a repeat of it: the refused record stays an error.
func TestDispatchRecord_RefusedByOtherGenerationIsError(t *testing.T) {
	cfg := lockTestConfig(vrouterv1.PhasePending, 0)
	cfg.Status.ObservedGeneration = 0
	r, api := newFakeReconciler(t, cfg)
	stale := readC1(t, api)
	bumpSpec(t, api, "set system host-name generation-3", 3)
	cur := readC1(t, api)
	cur.Status.ExecPID = 50
	cur.Status.ObservedGeneration = 3
	cur.Status.Phase = vrouterv1.PhaseApplying
	if err := api.Status().Update(t.Context(), cur); err != nil {
		t.Fatal(err)
	}
	_, err := r.checkReadyAndDispatch(t.Context(), stale, newGuestLockProvider(), &vrouterv1.VRouterTarget{})
	if !apierrors.IsConflict(err) {
		t.Fatalf("dispatch from the stale copy of generation 1 = %v, want the conflict of its record", err)
	}
	if got := readC1(t, api); got.Status.ExecPID != 50 {
		t.Fatalf("execPID %d, want 50 of generation 3", got.Status.ExecPID)
	}
}
