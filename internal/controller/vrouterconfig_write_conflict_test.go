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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// guestLockProvider models the guest lock of the apply script on one
// router. A script that starts while another run holds the lock exits at
// once with the busy exit code and loads nothing. A run holds the lock until
// finish is called. Like the daemon provider and the guest agent, it gives
// each result only once; a later poll of the same pid finds it lost.
type guestLockProvider struct {
	mu       sync.Mutex
	nextPID  int64
	holder   int64
	done     map[int64]*providertypes.ExecStatus
	consumed map[int64]bool
	loads    map[string]int
	// onExec runs inside ExecScript, after the script started.
	onExec func()
}

func newGuestLockProvider() *guestLockProvider {
	return &guestLockProvider{
		nextPID: 40, done: map[int64]*providertypes.ExecStatus{},
		consumed: map[int64]bool{}, loads: map[string]int{},
	}
}

func (*guestLockProvider) IsVMRunning(_ context.Context) (bool, error) { return true, nil }
func (*guestLockProvider) CheckReady(_ context.Context) error          { return nil }
func (p *guestLockProvider) ExecScript(_ context.Context, config, _ string, _ bool) (int64, error) {
	p.mu.Lock()
	p.nextPID++
	pid := p.nextPID
	if p.holder != 0 {
		p.done[pid] = &providertypes.ExecStatus{Exited: true, ExitCode: providertypes.ApplyBusyExitCode}
	} else {
		p.holder = pid
		p.loads[config]++
	}
	hook := p.onExec
	p.mu.Unlock()
	if hook != nil {
		hook()
	}
	return pid, nil
}
func (p *guestLockProvider) GetExecStatus(_ context.Context, pid int64) (*providertypes.ExecStatus, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.consumed[pid] {
		return nil, fmt.Errorf("no pending exec for pid %d: %w", pid, providertypes.ErrExecResultLost)
	}
	st, ok := p.done[pid]
	if !ok {
		return &providertypes.ExecStatus{}, nil
	}
	p.consumed[pid] = true
	return st, nil
}

// finish ends the run that holds the lock with exit code 0.
func (p *guestLockProvider) finish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.holder != 0 {
		p.done[p.holder] = &providertypes.ExecStatus{Exited: true}
		p.holder = 0
	}
}

func (p *guestLockProvider) loadsOf(config string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.loads[config]
}

func (p *guestLockProvider) totalLoads() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, v := range p.loads {
		n += v
	}
	return n
}

func lockTestConfig(phase string, execPID int64) *vrouterv1.VRouterConfig {
	cfg := &vrouterv1.VRouterConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name: "c1", Namespace: "default", Generation: 1,
			Finalizers: []string{vrouterv1.FinalizerName},
		},
		Spec: vrouterv1.VRouterConfigSpec{
			TargetRef: vrouterv1.NameRef{Name: "r1"},
			Config:    "generation-1",
		},
		Status: vrouterv1.VRouterConfigStatus{Phase: phase, ExecPID: execPID, ObservedGeneration: 1},
	}
	if execPID > 0 {
		now := metav1.Now()
		cfg.Status.ExecStartedTime = &now
	}
	return cfg
}

func readC1(t *testing.T, c client.Reader) *vrouterv1.VRouterConfig {
	t.Helper()
	var got vrouterv1.VRouterConfig
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "c1"}, &got); err != nil {
		t.Fatal(err)
	}
	return &got
}

// reconcileFromAPI runs one reconcile on an up-to-date copy and fails the
// test when the config shows Failed afterwards.
func reconcileFromAPI(t *testing.T, r *VRouterConfigReconciler, api client.Client, prov provider.Provider) error {
	t.Helper()
	_, err := r.checkReadyAndDispatch(t.Context(), readC1(t, api), prov, &vrouterv1.VRouterTarget{})
	if got := readC1(t, api); got.Status.Phase == vrouterv1.PhaseFailed {
		t.Fatalf("config is Failed (%s), want never Failed", got.Status.Message)
	}
	return err
}

// The fake client enforces the resourceVersion on a status Update, as the
// API server does. The tests below rely on it.
func TestFakeClient_StatusUpdateChecksResourceVersion(t *testing.T) {
	_, api := newFakeReconciler(t, lockTestConfig(vrouterv1.PhaseApplied, 0))
	stale := readC1(t, api)
	moved := readC1(t, api)
	moved.Labels = map[string]string{"touched": "true"}
	if err := api.Update(t.Context(), moved); err != nil {
		t.Fatal(err)
	}
	stale.Status.Phase = vrouterv1.PhasePending
	if err := api.Status().Update(t.Context(), stale); !apierrors.IsConflict(err) {
		t.Fatalf("status Update of a stale copy = %v, want a conflict", err)
	}
	if err := api.Update(t.Context(), stale); !apierrors.IsConflict(err) {
		t.Fatalf("Update of a stale copy = %v, want a conflict", err)
	}
}

// A poll from a cached copy with an execPID whose result an earlier
// reconcile already read finds the result lost. The reset to Pending is
// decided from that stale copy, so its Update is rejected, and nothing else
// happens: no apply, the config stays Applied.
func TestStaleExecPID_ConsumedResult_ResetRejected(t *testing.T) {
	r, api := newFakeReconciler(t, lockTestConfig(vrouterv1.PhaseApplying, 41))
	prov := newGuestLockProvider()
	prov.done[41] = &providertypes.ExecStatus{Exited: true}

	stale := readC1(t, api)
	if err := reconcileFromAPI(t, r, api, prov); err != nil {
		t.Fatalf("poll of the fresh copy: %v", err)
	}
	if got := readC1(t, api); got.Status.Phase != vrouterv1.PhaseApplied {
		t.Fatalf("phase after the first poll = %q, want Applied", got.Status.Phase)
	}

	_, err := r.checkReadyAndDispatch(t.Context(), stale, prov, &vrouterv1.VRouterTarget{})
	if !apierrors.IsConflict(err) {
		t.Fatalf("poll of the stale copy returned %v, want a conflict", err)
	}
	if got := readC1(t, api); got.Status.Phase != vrouterv1.PhaseApplied || got.Status.ExecPID != 0 {
		t.Fatalf("status after the stale poll = phase %q, execPID %d; want Applied, 0", got.Status.Phase, got.Status.ExecPID)
	}

	if err := reconcileFromAPI(t, r, api, prov); err != nil {
		t.Fatalf("reconcile after the cache caught up: %v", err)
	}
	if n := prov.totalLoads(); n != 0 {
		t.Fatalf("configuration loaded %d times, want 0 (generation 1 was already applied)", n)
	}
}

// The VRouterBinding controller updates the spec while ExecScript runs, so
// the record of that dispatch is rejected and its pid is lost. The next
// dispatch finds the first run holding the guest lock and exits busy; that
// is no failure, and the config is dispatched again until it is Applied for
// the newest generation.
func TestSpecUpdateDuringDispatch_BusyRetryConvergesToNewestGeneration(t *testing.T) {
	cfg := lockTestConfig(vrouterv1.PhasePending, 0)
	cfg.Status.ObservedGeneration = 0
	r, api := newFakeReconciler(t, cfg)
	prov := newGuestLockProvider()
	prov.onExec = func() {
		prov.onExec = nil
		cur := readC1(t, api)
		cur.Spec.Config = "generation-2"
		// The fake client does not bump the generation on a spec change.
		cur.Generation = 2
		if err := api.Update(context.Background(), cur); err != nil {
			t.Errorf("spec update during dispatch: %v", err)
		}
	}

	if err := reconcileFromAPI(t, r, api, prov); !apierrors.IsConflict(err) {
		t.Fatalf("dispatch of generation 1 = %v, want a conflict on its record", err)
	}
	if err := reconcileFromAPI(t, r, api, prov); err != nil {
		t.Fatalf("dispatch of generation 2 while generation 1 runs: %v", err)
	}
	if err := reconcileFromAPI(t, r, api, prov); err != nil {
		t.Fatalf("poll of the busy run: %v", err)
	}
	got := readC1(t, api)
	cond := findAppliedCondition(got.Status.Conditions)
	if got.Status.Phase != vrouterv1.PhasePending || got.Status.ExecPID != 0 || cond == nil || cond.Reason != reasonApplyBusy {
		t.Fatalf("status after the busy run = phase %q, execPID %d, condition %+v; want Pending, 0, reason %s",
			got.Status.Phase, got.Status.ExecPID, cond, reasonApplyBusy)
	}

	prov.finish()
	for i := range 3 {
		if err := reconcileFromAPI(t, r, api, prov); err != nil {
			t.Fatalf("reconcile %d after generation 1 ended: %v", i+1, err)
		}
		prov.finish()
	}
	got = readC1(t, api)
	if got.Status.Phase != vrouterv1.PhaseApplied || got.Status.ObservedGeneration != 2 {
		t.Fatalf("final status = phase %q, observedGeneration %d; want Applied, 2", got.Status.Phase, got.Status.ObservedGeneration)
	}
	if a, b := prov.loadsOf("generation-1"), prov.loadsOf("generation-2"); a != 1 || b != 1 {
		t.Fatalf("loads = generation-1 %d, generation-2 %d; want 1 each", a, b)
	}
}

// A stale copy from before the dispatch reaches the next reconcile only
// after the first run has ended and its result is recorded. The second
// dispatch then loads the same configuration again, with the same result.
// Its record is rejected, so the config stays Applied.
func TestStaleDispatchAfterFirstRunEnded_LoadsAgainAndStaysApplied(t *testing.T) {
	cfg := lockTestConfig(vrouterv1.PhasePending, 0)
	cfg.Status.ObservedGeneration = 0
	r, api := newFakeReconciler(t, cfg)
	prov := newGuestLockProvider()

	stale := readC1(t, api)
	if err := reconcileFromAPI(t, r, api, prov); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	prov.finish()
	if err := reconcileFromAPI(t, r, api, prov); err != nil {
		t.Fatalf("poll: %v", err)
	}

	_, err := r.checkReadyAndDispatch(t.Context(), stale, prov, &vrouterv1.VRouterTarget{})
	if !apierrors.IsConflict(err) {
		t.Fatalf("dispatch from the stale copy = %v, want a conflict on its record", err)
	}
	if got := readC1(t, api); got.Status.Phase != vrouterv1.PhaseApplied || got.Status.ExecPID != 0 {
		t.Fatalf("status after the stale dispatch = phase %q, execPID %d; want Applied, 0", got.Status.Phase, got.Status.ExecPID)
	}
	if n := prov.loadsOf("generation-1"); n != 2 {
		t.Fatalf("generation-1 loaded %d times, want 2", n)
	}
	if err := reconcileFromAPI(t, r, api, prov); err != nil {
		t.Fatalf("reconcile after the cache caught up: %v", err)
	}
	if n := prov.loadsOf("generation-1"); n != 2 {
		t.Fatalf("generation-1 loaded %d times after the cache caught up, want still 2", n)
	}
}

// logRecorder keeps the messages of a logr sink.
type logRecorder struct {
	mu   sync.Mutex
	msgs []string
}

func (l *logRecorder) logger() logr.Logger {
	return funcr.New(func(prefix, args string) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.msgs = append(l.msgs, args)
	}, funcr.Options{})
}

func (l *logRecorder) count(substr string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, m := range l.msgs {
		if strings.Contains(m, substr) {
			n++
		}
	}
	return n
}

// A write conflict logs one info line that names the object, the rejected
// write and the generation, and Reconcile returns the conflict, so that the
// manager queues the object again with its rate limiter.
func TestReconcile_WriteConflict_LogsOnceAndReturnsConflict(t *testing.T) {
	srv := httptest.NewServer(notReadyProxmox{})
	t.Cleanup(srv.Close)

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := vrouterv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cfg := lockTestConfig(vrouterv1.PhaseApplied, 0)
	api := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&vrouterv1.VRouterConfig{}).
		WithObjects(append([]client.Object{cfg}, proxmoxTargetObjects(srv.URL)...)...).Build()
	cache := &laggingCache{Client: api}
	r := &VRouterConfigReconciler{Client: cache, Scheme: scheme}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cfg)}

	// The cache takes its copy, then another writer changes the object.
	_ = readC1(t, cache)
	moved := readC1(t, api)
	moved.Labels = map[string]string{"touched": "true"}
	if err := api.Update(t.Context(), moved); err != nil {
		t.Fatal(err)
	}

	logs := &logRecorder{}
	ctx := logf.IntoContext(t.Context(), logs.logger())
	_, err := r.Reconcile(ctx, req)
	if !apierrors.IsConflict(err) {
		t.Fatalf("Reconcile returned %v, want a conflict", err)
	}
	if n := logs.count(`"write"="mark Pending after router not ready"`); n != 1 {
		t.Fatalf("conflict log lines = %d, want 1; logs: %q", n, logs.msgs)
	}
	if n := logs.count(`"object"="default/c1"`); n != 1 {
		t.Fatalf("the conflict log line does not name the object; logs: %q", logs.msgs)
	}
	if got := readC1(t, api); got.Status.Phase != vrouterv1.PhaseApplied {
		t.Fatalf("phase = %q, want Applied (the write decided from the stale copy must be rejected)", got.Status.Phase)
	}
}

func proxmoxTargetObjects(endpoint string) []client.Object {
	return []client.Object{
		&vrouterv1.VRouterTarget{
			ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "default"},
			Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
				Type:    vrouterv1.ProviderProxmox,
				Proxmox: &vrouterv1.ProxmoxConfig{VMID: 100, ClusterRef: vrouterv1.NameRef{Name: "pve"}},
			}},
		},
		&vrouterv1.ProxmoxCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "pve", Namespace: "default"},
			Spec: vrouterv1.ProxmoxClusterSpec{
				Endpoints:      []string{endpoint},
				CredentialsRef: vrouterv1.SecretReference{Name: "pve-creds"},
			},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "pve-creds", Namespace: "default"},
			Data: map[string][]byte{
				"api-token-id":     []byte("root@pam!test"),
				"api-token-secret": []byte("secret"),
			},
		},
	}
}

// notReadyProxmox is a Proxmox API for one running VM on node "pve1" whose
// guest agent does not answer.
type notReadyProxmox struct{}

func (notReadyProxmox) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var data any
	switch {
	case r.URL.Path == "/api2/json/cluster/resources":
		data = []map[string]any{{"vmid": 100, "node": "pve1"}}
	case strings.HasSuffix(r.URL.Path, "/status/current"):
		data = map[string]string{"status": "running"}
	default:
		http.Error(w, "guest agent is not running", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}
