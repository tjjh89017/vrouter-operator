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
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// syncAPI is a Proxmox API that lists VMs 100 and 101 on node "pve1" and
// reports both as running. It counts the cluster resource fetches. While
// down, every fetch fails with an error text that differs per call.
type syncAPI struct {
	mu      sync.Mutex
	fetches int
	down    bool
	// uptime is the uptime of VM 100 in seconds.
	uptime float64
}

func (a *syncAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var data any
	switch {
	case r.URL.Path == "/api2/json/cluster/resources":
		a.mu.Lock()
		a.fetches++
		n, down, uptime := a.fetches, a.down, a.uptime
		a.mu.Unlock()
		if down {
			http.Error(w, fmt.Sprintf("proxy error on request %d", n), http.StatusBadGateway)
			return
		}
		data = []map[string]any{
			{"vmid": 100, "node": "pve1", "uptime": uptime},
			{"vmid": 101, "node": "pve1", "uptime": 100000},
		}
	case strings.HasSuffix(r.URL.Path, "/status/current"):
		data = map[string]string{"status": "running"}
	default:
		http.Error(w, "not served", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func (a *syncAPI) fetchCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.fetches
}

const syncTestInterval = time.Minute

// syncFixture returns a fake API with ProxmoxCluster "pve" (finalizer set,
// guest uptime check off) and the targets r1 (VM 100) and r2 (VM 101).
// Both targets report a running VM.
func syncFixture(t *testing.T, endpoint string) (client.WithWatch, *runtime.Scheme) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := vrouterv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	target := func(name string, vmid int) *vrouterv1.VRouterTarget {
		return &vrouterv1.VRouterTarget{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
				Type:    vrouterv1.ProviderProxmox,
				Proxmox: &vrouterv1.ProxmoxConfig{VMID: vmid, ClusterRef: vrouterv1.NameRef{Name: "pve"}},
			}},
			Status: vrouterv1.VRouterTargetStatus{VMRunning: true},
		}
	}
	objs := []client.Object{
		&vrouterv1.ProxmoxCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "pve", Namespace: "default", Finalizers: []string{vrouterv1.FinalizerName}},
			Spec: vrouterv1.ProxmoxClusterSpec{
				Endpoints:        []string{endpoint},
				CredentialsRef:   vrouterv1.SecretReference{Name: "pve-creds"},
				SyncInterval:     metav1.Duration{Duration: syncTestInterval},
				CheckGuestUptime: new(false),
			},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "pve-creds", Namespace: "default"},
			Data: map[string][]byte{
				"api-token-id":     []byte("root@pam!test"),
				"api-token-secret": []byte("secret"),
			},
		},
		target("r1", 100),
		target("r2", 101),
	}
	api := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&vrouterv1.ProxmoxCluster{}, &vrouterv1.VRouterTarget{}).
		WithObjects(objs...).Build()
	return api, scheme
}

var pveKey = client.ObjectKey{Namespace: "default", Name: "pve"}

func readTarget(t *testing.T, c client.Reader, name string) *vrouterv1.VRouterTarget {
	t.Helper()
	var tgt vrouterv1.VRouterTarget
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: name}, &tgt); err != nil {
		t.Fatal(err)
	}
	return &tgt
}

func stopVM(t *testing.T, c client.Client, name string) { //nolint:unparam // a helper for any target, like readTarget
	t.Helper()
	tgt := readTarget(t, c, name)
	tgt.Status.VMRunning = false
	if err := c.Status().Update(t.Context(), tgt); err != nil {
		t.Fatal(err)
	}
}
