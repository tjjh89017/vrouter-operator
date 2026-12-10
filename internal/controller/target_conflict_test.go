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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// guestCallLog wraps the counting Proxmox API and records the path of every
// request, so a test can prove that a reconcile made no call at all.
type guestCallLog struct {
	pve   *scriptCountingProxmox
	mu    sync.Mutex
	paths []string
}

func (g *guestCallLog) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	g.paths = append(g.paths, r.URL.Path)
	g.mu.Unlock()
	g.pve.ServeHTTP(w, r)
}

func (g *guestCallLog) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.paths)
}

// fileWrites counts the script uploads into the guest.
func (g *guestCallLog) fileWrites() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, p := range g.paths {
		if strings.HasSuffix(p, "/agent/file-write") {
			n++
		}
	}
	return n
}

// cacheWithoutConfig stands in for an informer cache that has not yet
// received the create event of one VRouterConfig: List leaves it out.
// Writes and other reads go to the API. With lists > 0 the config arrives
// after that many VRouterConfig lists.
type cacheWithoutConfig struct {
	client.Client
	hidden string
	lists  int
	seen   int
}

func (c *cacheWithoutConfig) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	cfgs, ok := list.(*vrouterv1.VRouterConfigList)
	if !ok {
		return nil
	}
	c.seen++
	if c.lists > 0 && c.seen > c.lists {
		return nil
	}
	kept := cfgs.Items[:0]
	for _, item := range cfgs.Items {
		if item.Name != c.hidden {
			kept = append(kept, item)
		}
	}
	cfgs.Items = kept
	return nil
}

var conflictEpoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// conflictConfig builds a VRouterConfig on target r1 that was created
// ageSeconds after conflictEpoch.
func conflictConfig(name string, ageSeconds int) *vrouterv1.VRouterConfig {
	return &vrouterv1.VRouterConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "default", Generation: 1,
			Finalizers:        []string{vrouterv1.FinalizerName},
			CreationTimestamp: metav1.NewTime(conflictEpoch.Add(time.Duration(ageSeconds) * time.Second)),
		},
		Spec: vrouterv1.VRouterConfigSpec{
			TargetRef: vrouterv1.NameRef{Name: "r1"},
			Config:    "system {\n    host-name " + name + "\n}",
		},
	}
}

// newConflictFixture serves a fake Proxmox API for target r1 and returns an
// API client seeded with objs plus that target.
func newConflictFixture(t *testing.T, objs ...client.Object) (client.Client, *guestCallLog) {
	t.Helper()
	calls := &guestCallLog{pve: &scriptCountingProxmox{}}
	srv := httptest.NewServer(calls)
	t.Cleanup(srv.Close)

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := vrouterv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objs = append(objs,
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
				Endpoints:      []string{srv.URL},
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
	)
	api := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&vrouterv1.VRouterConfig{}).
		WithObjects(objs...).Build()
	return api, calls
}

func reconcileConfig(t *testing.T, r *VRouterConfigReconciler, name string) {
	t.Helper()
	req := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: name}}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatalf("reconcile %s: %v", name, err)
	}
}

func fetchConfig(t *testing.T, cl client.Client, name string) *vrouterv1.VRouterConfig {
	t.Helper()
	var cfg vrouterv1.VRouterConfig
	if err := cl.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: name}, &cfg); err != nil {
		t.Fatal(err)
	}
	return &cfg
}

// expectTargetConflict checks the status of a config that is not applied
// because activeName uses its target.
func expectTargetConflict(t *testing.T, cfg *vrouterv1.VRouterConfig, activeName string) {
	t.Helper()
	cond := meta.FindStatusCondition(cfg.Status.Conditions, vrouterv1.ConditionApplied)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != vrouterv1.ReasonTargetConflict {
		t.Fatalf("%s: Applied condition = %+v, want False/%s", cfg.Name, cond, vrouterv1.ReasonTargetConflict)
	}
	if !strings.Contains(cond.Message, "default/"+activeName) || cfg.Status.Message != cond.Message {
		t.Fatalf("%s: message = %q, condition message = %q; want both to name default/%s",
			cfg.Name, cfg.Status.Message, cond.Message, activeName)
	}
	if cfg.Status.Phase != vrouterv1.PhasePending || cfg.Status.ExecPID != 0 {
		t.Fatalf("%s: phase %q, execPID %d; want Pending, 0", cfg.Name, cfg.Status.Phase, cfg.Status.ExecPID)
	}
}

func TestTargetConflict_YoungerConfigMakesNoGuestCall(t *testing.T) {
	api, calls := newConflictFixture(t, conflictConfig("older", 0), conflictConfig("younger", 1))
	r := &VRouterConfigReconciler{Client: api, Scheme: api.Scheme()}

	reconcileConfig(t, r, "younger")
	if n := calls.count(); n != 0 {
		t.Fatalf("the reconcile of the younger config made %d Proxmox calls, want 0: %v", n, calls.paths)
	}
	expectTargetConflict(t, fetchConfig(t, api, "younger"), "older")

	reconcileConfig(t, r, "older")
	reconcileConfig(t, r, "older")
	if got := fetchConfig(t, api, "older"); got.Status.Phase != vrouterv1.PhaseApplied {
		t.Fatalf("older: phase %q, want Applied", got.Status.Phase)
	}
	if n := calls.pve.runs(); n != 1 {
		t.Fatalf("apply script ran %d times, want 1 (the older config only)", n)
	}

	before := calls.count()
	reconcileConfig(t, r, "younger")
	if n := calls.count() - before; n != 0 {
		t.Fatalf("a second reconcile of the younger config made %d Proxmox calls, want 0", n)
	}
}

// Two configs created in the same second tie on creationTimestamp, and the
// name decides. The config that sorts last can reach the cache first and
// apply. Once the other one is in the cache, the first one stops and the
// active one applies, so the router ends with the active configuration.
func TestTargetConflict_TieSeenLateConverges(t *testing.T) {
	api, calls := newConflictFixture(t, conflictConfig("a", 0), conflictConfig("b", 0))
	early := &VRouterConfigReconciler{
		Client: &cacheWithoutConfig{Client: api, hidden: "a"}, Scheme: api.Scheme(),
	}
	reconcileConfig(t, early, "b")
	reconcileConfig(t, early, "b")
	if got := fetchConfig(t, api, "b"); got.Status.Phase != vrouterv1.PhaseApplied {
		t.Fatalf("b before a is in the cache: phase %q, want Applied", got.Status.Phase)
	}

	r := &VRouterConfigReconciler{Client: api, Scheme: api.Scheme()}
	before := calls.count()
	reconcileConfig(t, r, "b")
	if n := calls.count() - before; n != 0 {
		t.Fatalf("b made %d Proxmox calls after it saw a, want 0", n)
	}
	expectTargetConflict(t, fetchConfig(t, api, "b"), "a")

	reconcileConfig(t, r, "a")
	reconcileConfig(t, r, "a")
	if got := fetchConfig(t, api, "a"); got.Status.Phase != vrouterv1.PhaseApplied {
		t.Fatalf("a: phase %q, want Applied", got.Status.Phase)
	}
	if n := calls.pve.runs(); n != 2 {
		t.Fatalf("apply script ran %d times, want 2 (b, then a)", n)
	}
}

// The readiness check before a dispatch can take seconds. A config that sorts
// first and reaches the cache during it stops the dispatch: no script upload,
// no script run.
func TestTargetConflict_ConfigArrivingBeforeDispatchStopsIt(t *testing.T) {
	api, calls := newConflictFixture(t, conflictConfig("a", 0), conflictConfig("b", 0))
	r := &VRouterConfigReconciler{
		Client: &cacheWithoutConfig{Client: api, hidden: "a", lists: 1}, Scheme: api.Scheme(),
	}
	reconcileConfig(t, r, "b")
	if n := calls.fileWrites(); n != 0 {
		t.Fatalf("b wrote %d files into the guest, want 0", n)
	}
	if n := calls.pve.runs(); n != 0 {
		t.Fatalf("apply script ran %d times, want 0", n)
	}
	expectTargetConflict(t, fetchConfig(t, api, "b"), "a")
}

// A cluster from before the rule can have two Applied configs on one target,
// and the router holds whichever applied last. The younger one stops and
// makes the older one apply once more.
func TestTargetConflict_AppliedYoungerConfigMakesActiveApplyAgain(t *testing.T) {
	older, younger := conflictConfig("older", 0), conflictConfig("younger", 1)
	api, calls := newConflictFixture(t, older, younger)
	for _, name := range []string{"older", "younger"} {
		c := fetchConfig(t, api, name)
		c.Status.Phase = vrouterv1.PhaseApplied
		c.Status.ObservedGeneration = c.Generation
		if err := api.Status().Update(t.Context(), c); err != nil {
			t.Fatal(err)
		}
	}
	r := &VRouterConfigReconciler{Client: api, Scheme: api.Scheme()}

	reconcileConfig(t, r, "younger")
	expectTargetConflict(t, fetchConfig(t, api, "younger"), "older")
	if got := fetchConfig(t, api, "older"); got.Status.ObservedGeneration != 0 {
		t.Fatalf("older: observedGeneration %d, want 0 so that it applies again", got.Status.ObservedGeneration)
	}

	reconcileConfig(t, r, "older")
	reconcileConfig(t, r, "older")
	reconcileConfig(t, r, "younger")
	reconcileConfig(t, r, "older")
	got := fetchConfig(t, api, "older")
	if got.Status.Phase != vrouterv1.PhaseApplied || got.Status.ObservedGeneration != got.Generation {
		t.Fatalf("older: phase %q, observedGeneration %d; want Applied, %d",
			got.Status.Phase, got.Status.ObservedGeneration, got.Generation)
	}
	if n := calls.pve.runs(); n != 1 {
		t.Fatalf("apply script ran %d times, want 1 (the older config once)", n)
	}
}

// A config that never ran on the router does not make the active one apply
// again.
func TestTargetConflict_NewYoungerConfigLeavesActiveAlone(t *testing.T) {
	older := conflictConfig("older", 0)
	api, calls := newConflictFixture(t, older, conflictConfig("younger", 1))
	r := &VRouterConfigReconciler{Client: api, Scheme: api.Scheme()}
	reconcileConfig(t, r, "older")
	reconcileConfig(t, r, "older")

	reconcileConfig(t, r, "younger")
	reconcileConfig(t, r, "older")
	if got := fetchConfig(t, api, "older"); got.Status.ObservedGeneration != got.Generation {
		t.Fatalf("older: observedGeneration %d, want %d", got.Status.ObservedGeneration, got.Generation)
	}
	if n := calls.pve.runs(); n != 1 {
		t.Fatalf("apply script ran %d times, want 1", n)
	}
}

func TestTargetConflict_DeletingActiveConfigAppliesTheNext(t *testing.T) {
	api, calls := newConflictFixture(t, conflictConfig("older", 0), conflictConfig("younger", 1))
	r := &VRouterConfigReconciler{Client: api, Scheme: api.Scheme()}

	reconcileConfig(t, r, "older")
	reconcileConfig(t, r, "older")
	reconcileConfig(t, r, "younger")
	expectTargetConflict(t, fetchConfig(t, api, "younger"), "older")

	older := fetchConfig(t, api, "older")
	if reqs := r.configsOnSameTarget(t.Context(), older); len(reqs) != 1 || reqs[0].Name != "younger" {
		t.Fatalf("a delete of the older config queues %v, want only default/younger", reqs)
	}
	if err := api.Delete(t.Context(), older); err != nil {
		t.Fatal(err)
	}
	reconcileConfig(t, r, "older") // removes the finalizer

	reconcileConfig(t, r, "younger")
	reconcileConfig(t, r, "younger")
	got := fetchConfig(t, api, "younger")
	if got.Status.Phase != vrouterv1.PhaseApplied {
		t.Fatalf("younger after the delete: phase %q, message %q; want Applied", got.Status.Phase, got.Status.Message)
	}
	if n := calls.pve.runs(); n != 2 {
		t.Fatalf("apply script ran %d times, want 2 (older, then younger)", n)
	}
}

func TestTargetConflict_SingleConfigAppliesOnce(t *testing.T) {
	api, calls := newConflictFixture(t, conflictConfig("only", 0))
	r := &VRouterConfigReconciler{Client: api, Scheme: api.Scheme()}

	reconcileConfig(t, r, "only") // dispatch
	reconcileConfig(t, r, "only") // poll: Applied
	reconcileConfig(t, r, "only") // steady state
	if got := fetchConfig(t, api, "only"); got.Status.Phase != vrouterv1.PhaseApplied {
		t.Fatalf("phase %q, want Applied", got.Status.Phase)
	}
	if n := calls.pve.runs(); n != 1 {
		t.Fatalf("apply script ran %d times, want 1", n)
	}
}

func TestActiveConfigOtherThan_Order(t *testing.T) {
	at := func(ns, name string, sec int, target vrouterv1.NameRef) vrouterv1.VRouterConfig {
		return vrouterv1.VRouterConfig{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: ns, Name: name,
				CreationTimestamp: metav1.NewTime(conflictEpoch.Add(time.Duration(sec) * time.Second)),
			},
			Spec: vrouterv1.VRouterConfigSpec{TargetRef: target},
		}
	}
	r1 := vrouterv1.NameRef{Name: "r1"}
	deleting := at("default", "a-deleting", 0, r1)
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{vrouterv1.FinalizerName}

	tests := []struct {
		name   string
		cfg    vrouterv1.VRouterConfig
		others []vrouterv1.VRouterConfig
		want   string
	}{
		{"older wins", at("default", "a", 5, r1), []vrouterv1.VRouterConfig{at("default", "z", 4, r1)}, "default/z"},
		{"younger loses to nothing", at("default", "z", 4, r1), []vrouterv1.VRouterConfig{at("default", "a", 5, r1)}, ""},
		{"tie goes to the first name", at("default", "b", 4, r1), []vrouterv1.VRouterConfig{at("default", "a", 4, r1)}, "default/a"},
		{"tie, first name is active", at("default", "a", 4, r1), []vrouterv1.VRouterConfig{at("default", "b", 4, r1)}, ""},
		{"tie goes to the first namespace", at("ns-b", "a", 4, vrouterv1.NameRef{Namespace: "default", Name: "r1"}),
			[]vrouterv1.VRouterConfig{at("default", "z", 4, r1)}, "default/z"},
		{"oldest of several", at("default", "c", 9, r1),
			[]vrouterv1.VRouterConfig{at("default", "b", 3, r1), at("default", "a", 2, r1), at("default", "d", 1, r1)}, "default/d"},
		{"a deleting config does not count", at("default", "b", 4, r1), []vrouterv1.VRouterConfig{deleting}, ""},
		{"another target does not count", at("default", "b", 4, r1),
			[]vrouterv1.VRouterConfig{at("default", "a", 0, vrouterv1.NameRef{Name: "r2"})}, ""},
		{"same name in another namespace is another target", at("default", "b", 4, r1),
			[]vrouterv1.VRouterConfig{at("other", "a", 0, r1)}, ""},
		{"the config itself does not count", at("default", "b", 4, r1), []vrouterv1.VRouterConfig{at("default", "b", 0, r1)}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ""
			if active := activeConfigOtherThan(&tc.cfg, tc.others); active != nil {
				got = active.Namespace + "/" + active.Name
			}
			if got != tc.want {
				t.Fatalf("active config = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTargetUseChanged_PassesOnlyTargetChanges(t *testing.T) {
	base := conflictConfig("c", 0)
	status := base.DeepCopy()
	status.Status.Phase = vrouterv1.PhaseApplied
	retarget := base.DeepCopy()
	retarget.Spec.TargetRef.Name = "r2"
	deleting := base.DeepCopy()
	now := metav1.Now()
	deleting.DeletionTimestamp = &now

	for name, tc := range map[string]struct {
		newObj *vrouterv1.VRouterConfig
		want   bool
	}{
		"status update": {status, false},
		"retarget":      {retarget, true},
		"delete starts": {deleting, true},
	} {
		if got := targetUseChanged.Update(updateEvent(base, tc.newObj)); got != tc.want {
			t.Errorf("%s: predicate = %v, want %v", name, got, tc.want)
		}
	}
}

func updateEvent(oldObj, newObj client.Object) event.UpdateEvent {
	return event.UpdateEvent{ObjectOld: oldObj, ObjectNew: newObj}
}

// A conflict report written from a stale read fails with a conflict, which
// the reconcile returns so that the manager queues the config again.
func TestTargetConflict_StaleReportWriteReturnsConflict(t *testing.T) {
	api, _ := newConflictFixture(t, conflictConfig("older", 0), conflictConfig("younger", 1))
	r := &VRouterConfigReconciler{Client: api, Scheme: api.Scheme()}
	stale := fetchConfig(t, api, "younger")
	fresh := stale.DeepCopy()
	fresh.Status.Message = "written by another reconcile"
	if err := api.Status().Update(t.Context(), fresh); err != nil {
		t.Fatal(err)
	}

	done, err := r.stopOnTargetConflict(t.Context(), stale)
	if !done || !apierrors.IsConflict(err) {
		t.Fatalf("stopOnTargetConflict = %v, %v; want true and a conflict", done, err)
	}
	if got := fetchConfig(t, api, "younger"); got.Status.Message != fresh.Status.Message {
		t.Fatalf("message = %q, want the newer write kept", got.Status.Message)
	}
}
