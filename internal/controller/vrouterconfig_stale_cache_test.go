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
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// scriptCountingProxmox is a Proxmox API for one VM on node "pve1". Every
// guest command exits with code 0 and the output of fakeGuestOutput; it
// counts the apply
// script runs that load the configuration. It models the guest lock of the
// apply script: a script run holds the lock until its exit status is read,
// and a script that starts meanwhile exits at once with the busy exit code.
type scriptCountingProxmox struct {
	mu         sync.Mutex
	nextPID    int64
	scriptRuns int
	lockHolder int64
	busyPIDs   map[int64]bool
	outputs    map[int64]string
}

func (f *scriptCountingProxmox) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var data any = map[string]string{}
	switch {
	case r.URL.Path == "/api2/json/cluster/resources":
		data = []map[string]any{{"vmid": 100, "node": "pve1"}}
	case strings.HasSuffix(r.URL.Path, "/status/current"):
		data = map[string]string{"status": "running"}
	case strings.HasSuffix(r.URL.Path, "/agent/exec"):
		var body struct {
			Command []string `json:"command"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.nextPID++
		if f.outputs == nil {
			f.outputs = map[int64]string{}
		}
		f.outputs[f.nextPID] = fakeGuestOutput(body.Command)
		if len(body.Command) > 0 && body.Command[0] == "/bin/vbash" {
			if f.lockHolder != 0 {
				if f.busyPIDs == nil {
					f.busyPIDs = map[int64]bool{}
				}
				f.busyPIDs[f.nextPID] = true
			} else {
				f.lockHolder = f.nextPID
				f.scriptRuns++
			}
		}
		data = map[string]int64{"pid": f.nextPID}
		f.mu.Unlock()
	case strings.HasSuffix(r.URL.Path, "/agent/exec-status"):
		pid, _ := strconv.ParseInt(r.URL.Query().Get("pid"), 10, 64)
		f.mu.Lock()
		busy := f.busyPIDs[pid]
		if pid == f.lockHolder {
			f.lockHolder = 0
		}
		out, ok := f.outputs[pid]
		if !ok {
			out = fakeGuestOutput(nil)
		}
		f.mu.Unlock()
		data = map[string]any{
			"exited": 1, "exitcode": 0,
			"out-data": base64.StdEncoding.EncodeToString([]byte(out)),
		}
		if busy {
			data = map[string]any{"exited": 1, "exitcode": providertypes.ApplyBusyExitCode}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func (f *scriptCountingProxmox) runs() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.scriptRuns
}

// laggingCache stands in for the informer cache before it has received the
// watch event of a status patch: Get of a VRouterConfig returns the copy
// taken at the first Get, while writes and every other read go to the API.
type laggingCache struct {
	client.Client
	mu     sync.Mutex
	frozen *vrouterv1.VRouterConfig
}

func (c *laggingCache) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	cfg, ok := obj.(*vrouterv1.VRouterConfig)
	if !ok {
		return c.Client.Get(ctx, key, obj, opts...)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.frozen == nil {
		if err := c.Client.Get(ctx, key, cfg, opts...); err != nil {
			return err
		}
		c.frozen = cfg.DeepCopy()
		return nil
	}
	c.frozen.DeepCopyInto(cfg)
	return nil
}

// catchUp delivers the pending watch events: the next Get reads the API.
func (c *laggingCache) catchUp() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.frozen = nil
}

// A watch event that arrives while ExecScript runs queues the config again,
// and the work queue runs it right after the dispatching reconcile returns.
// The informer cache may not have the status write of that dispatch yet, so
// that reconcile dispatches again. The second script exits on the guest lock
// without loading anything, its record is rejected because the cached copy
// is stale, and the status keeps the first pid. The config never shows
// Failed and ends Applied after one load.
func TestReconcile_StaleCachedStatusKeepsFirstPIDAndEndsApplied(t *testing.T) {
	pve := &scriptCountingProxmox{}
	srv := httptest.NewServer(pve)
	t.Cleanup(srv.Close)

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := vrouterv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cfg := &vrouterv1.VRouterConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name: "c1", Namespace: "default", Generation: 1,
			Finalizers: []string{vrouterv1.FinalizerName},
		},
		Spec: vrouterv1.VRouterConfigSpec{
			TargetRef: vrouterv1.NameRef{Name: "r1"},
			Config:    "system {\n    host-name r1\n}",
		},
	}
	api := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&vrouterv1.VRouterConfig{}).
		WithObjects(
			cfg,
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
		).Build()

	cache := &laggingCache{Client: api}
	r := &VRouterConfigReconciler{Client: cache, Scheme: scheme}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cfg)}
	status := func() vrouterv1.VRouterConfigStatus {
		t.Helper()
		var got vrouterv1.VRouterConfig
		if err := api.Get(t.Context(), req.NamespacedName, &got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase == vrouterv1.PhaseFailed {
			t.Fatalf("status = Failed (%s), want never Failed", got.Status.Message)
		}
		return got.Status
	}

	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatalf("reconcile 1: %v", err)
	}
	firstPID := status().ExecPID
	if firstPID == 0 {
		t.Fatal("reconcile 1 recorded no dispatch")
	}

	// The cache still returns the copy from before the dispatch. The record
	// of the second dispatch is rejected, and the manager queues it again.
	if _, err := r.Reconcile(t.Context(), req); !apierrors.IsConflict(err) {
		t.Fatalf("reconcile 2 = %v, want a conflict on the record of the second dispatch", err)
	}
	if pid := status().ExecPID; pid != firstPID {
		t.Fatalf("execPID after the stale reconcile = %d, want the first pid %d", pid, firstPID)
	}

	cache.catchUp()
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatalf("reconcile 3: %v", err)
	}

	if n := pve.runs(); n != 1 {
		t.Fatalf("apply script loaded the configuration %d times for generation 1, want 1", n)
	}
	if got := status(); got.Phase != vrouterv1.PhaseApplied || got.ExecPID != 0 || got.ObservedGeneration != 1 {
		t.Fatalf("status = phase %q, execPID %d, observedGeneration %d; want Applied, 0, 1",
			got.Phase, got.ExecPID, got.ObservedGeneration)
	}
}
