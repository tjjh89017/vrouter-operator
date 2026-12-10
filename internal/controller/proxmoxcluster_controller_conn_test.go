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
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// should reuse pooled connections across syncs instead of opening a new
// TLS connection for every cluster-resources fetch and guest-uptime exec.
func TestProxmoxClusterSync_ReusesConnectionsAcrossSyncs(t *testing.T) {
	const syncs = 20
	var newConns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api2/json/cluster/resources":
			_, _ = w.Write([]byte(`{"data":[{"vmid":100,"node":"pve1","uptime":1000}]}`))
		case "/api2/json/nodes/pve1/qemu/100/agent/exec":
			_, _ = w.Write([]byte(`{"data":{"pid":7}}`))
		case "/api2/json/nodes/pve1/qemu/100/agent/exec-status":
			out := base64.StdEncoding.EncodeToString([]byte("1000.00 2000.00"))
			_, _ = fmt.Fprintf(w, `{"data":{"exited":1,"out-data":%q}}`, out)
		default:
			http.NotFound(w, r)
		}
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.StartTLS()
	defer srv.Close()

	cluster := &vrouterv1.ProxmoxCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster1", Namespace: "default"},
		Spec: vrouterv1.ProxmoxClusterSpec{
			Endpoints:             []string{srv.URL},
			InsecureSkipTLSVerify: true,
		},
	}
	r := &ProxmoxClusterReconciler{}
	ctx := context.Background()

	for i := range syncs {
		if _, err := r.fetchClusterResources(ctx, cluster, "id", "secret"); err != nil {
			t.Fatalf("sync %d: fetchClusterResources: %v", i, err)
		}
		if _, err := r.fetchGuestUptime(ctx, cluster, "pve1", 100, "id", "secret"); err != nil {
			t.Fatalf("sync %d: fetchGuestUptime: %v", i, err)
		}
	}

	got := newConns.Load()
	t.Logf("%d syncs (fetchClusterResources + fetchGuestUptime) opened %d TCP/TLS connections", syncs, got)
	if got != 1 {
		t.Errorf("opened %d connections over %d sequential syncs, want 1", got, syncs)
	}
}
