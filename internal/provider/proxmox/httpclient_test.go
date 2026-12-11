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

package proxmox

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// authServer is a fake Proxmox API that answers /status/current for any
// VMID, counts accepted TCP connections and records, per VMID, every
// Authorization header it receives.
type authServer struct {
	srv      *httptest.Server
	newConns atomic.Int64

	mu    sync.Mutex
	authz map[string][]string // VMID path segment -> Authorization headers seen
}

func newAuthServer(t *testing.T, useTLS bool) *authServer {
	t.Helper()
	s := &authServer{authz: map[string][]string{}}
	s.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// /api2/json/nodes/<node>/qemu/<vmid>/status/current
		parts := strings.Split(r.URL.Path, "/")
		if len(parts) != 9 || parts[8] != "current" {
			http.NotFound(w, r)
			return
		}
		s.mu.Lock()
		s.authz[parts[6]] = append(s.authz[parts[6]], r.Header.Get("Authorization"))
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"status":"running"}}`))
	}))
	s.srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			s.newConns.Add(1)
		}
	}
	if useTLS {
		s.srv.StartTLS()
	} else {
		s.srv.Start()
	}
	t.Cleanup(s.srv.Close)
	return s
}

func (s *authServer) headersFor(vmid int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.authz[fmt.Sprint(vmid)]...)
}

// clusterFixture is one ProxmoxCluster with its own credentials Secret.
type clusterFixture struct {
	cluster *vrouterv1.ProxmoxCluster
	secret  *corev1.Secret
	vmid    int
}

func newClusterFixture(name, endpoint string, insecure bool, vmid int) clusterFixture {
	return clusterFixture{
		cluster: &vrouterv1.ProxmoxCluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: vrouterv1.ProxmoxClusterSpec{
				Endpoints:             []string{endpoint},
				CredentialsRef:        vrouterv1.SecretReference{Name: name + "-creds"},
				InsecureSkipTLSVerify: insecure,
			},
		},
		secret: &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-creds", Namespace: "default"},
			Data: map[string][]byte{
				"api-token-id":     []byte(name + "@pve!token"),
				"api-token-secret": []byte(name + "-secret"),
			},
		},
		vmid: vmid,
	}
}

func (f clusterFixture) wantAuth() string {
	return fmt.Sprintf("PVEAPIToken=%s@pve!token=%s-secret", f.cluster.Name, f.cluster.Name)
}

func newFixtureClient(t *testing.T, fixtures ...clusterFixture) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("register corev1 scheme: %v", err)
	}
	if err := vrouterv1.AddToScheme(scheme); err != nil {
		t.Fatalf("register vrouterv1 scheme: %v", err)
	}
	b := fake.NewClientBuilder().WithScheme(scheme)
	for _, f := range fixtures {
		b = b.WithObjects(f.secret)
	}
	return b.Build()
}

// isRunningVia builds a fresh Provider for f, the same way every reconcile
// does, and makes one API call with it.
func isRunningVia(ctx context.Context, cl client.Client, f clusterFixture) error {
	p, err := New(ctx, &vrouterv1.ProxmoxConfig{VMID: f.vmid}, f.cluster, testNode, cl, nil)
	if err != nil {
		return err
	}
	running, err := p.IsVMRunning(ctx)
	if err != nil {
		return err
	}
	if !running {
		return fmt.Errorf("IsVMRunning() = false, want true")
	}
	return nil
}

// should reuse one pooled connection when every reconcile builds a new
// Provider for the same cluster, instead of opening a new TLS connection per
// reconcile and leaving the old one idle until the idle timeout.
func TestNew_ReusesConnectionsAcrossProviders(t *testing.T) {
	const calls = 20
	srv := newAuthServer(t, true)
	f := newClusterFixture("reuse", srv.srv.URL, true, 101)
	cl := newFixtureClient(t, f)

	for i := range calls {
		if err := isRunningVia(context.Background(), cl, f); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}

	got := srv.newConns.Load()
	t.Logf("%d sequential Provider constructions + calls opened %d TCP/TLS connections", calls, got)
	if got != 1 {
		t.Errorf("opened %d connections over %d sequential calls, want 1", got, calls)
	}
}

// should never send one cluster's credentials to another cluster, and should
// never reuse a connection set up without certificate verification for a
// cluster that requires verification.
func TestNew_IsolatesClustersByTLSAndCredentials(t *testing.T) {
	ctx := context.Background()
	tlsSrv := newAuthServer(t, true)
	plainSrv := newAuthServer(t, false)

	insecureA := newClusterFixture("cluster-a", tlsSrv.srv.URL, true, 101)
	insecureD := newClusterFixture("cluster-d", tlsSrv.srv.URL, true, 102)
	verifiedB := newClusterFixture("cluster-b", plainSrv.srv.URL, false, 103)
	verifiedC := newClusterFixture("cluster-c", tlsSrv.srv.URL, false, 104)
	cl := newFixtureClient(t, insecureA, insecureD, verifiedB, verifiedC)

	for i := range 5 {
		for _, f := range []clusterFixture{insecureA, verifiedB, insecureD} {
			if err := isRunningVia(ctx, cl, f); err != nil {
				t.Fatalf("round %d, %s: %v", i, f.cluster.Name, err)
			}
		}
	}

	// The insecure pool now holds a warm connection to tlsSrv. A cluster that
	// verifies TLS must not use it: its handshake must fail on the
	// self-signed test certificate.
	err := isRunningVia(ctx, cl, verifiedC)
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("verified cluster against self-signed server: err = %v, want a certificate error", err)
	}

	for _, tc := range []struct {
		srv *authServer
		f   clusterFixture
		n   int
	}{
		{tlsSrv, insecureA, 5},
		{tlsSrv, insecureD, 5},
		{plainSrv, verifiedB, 5},
		{tlsSrv, verifiedC, 0},
	} {
		got := tc.srv.headersFor(tc.f.vmid)
		if len(got) != tc.n {
			t.Errorf("%s: server saw %d requests, want %d", tc.f.cluster.Name, len(got), tc.n)
		}
		for _, h := range got {
			if h != tc.f.wantAuth() {
				t.Errorf("%s: request carried Authorization %q, want %q", tc.f.cluster.Name, h, tc.f.wantAuth())
			}
		}
	}
	if got := plainSrv.headersFor(insecureA.vmid); len(got) != 0 {
		t.Errorf("cluster-a credentials reached the cluster-b server: %v", got)
	}
	if got := tlsSrv.headersFor(verifiedB.vmid); len(got) != 0 {
		t.Errorf("cluster-b credentials reached the cluster-a server: %v", got)
	}
}

// should apply a change of insecureSkipTLSVerify or of the endpoints at the
// next Provider construction, even while pooled connections exist.
func TestNew_SpecChangeTakesEffectOnNextProvider(t *testing.T) {
	ctx := context.Background()
	tlsSrv := newAuthServer(t, true)
	plainSrv := newAuthServer(t, false)
	f := newClusterFixture("flip", tlsSrv.srv.URL, true, 101)
	cl := newFixtureClient(t, f)

	if err := isRunningVia(ctx, cl, f); err != nil {
		t.Fatalf("insecure call: %v", err)
	}

	f.cluster.Spec.InsecureSkipTLSVerify = false
	if err := isRunningVia(ctx, cl, f); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("after enabling verification: err = %v, want a certificate error", err)
	}

	f.cluster.Spec.Endpoints = []string{plainSrv.srv.URL}
	if err := isRunningVia(ctx, cl, f); err != nil {
		t.Fatalf("after endpoint change: %v", err)
	}
	if got := len(plainSrv.headersFor(f.vmid)); got != 1 {
		t.Errorf("new endpoint saw %d requests, want 1", got)
	}
	if got := len(tlsSrv.headersFor(f.vmid)); got != 1 {
		t.Errorf("old endpoint saw %d requests, want 1 (from before the change)", got)
	}
}

// should keep credentials isolated and connections bounded when several
// reconcile workers build Providers for different clusters at the same time.
// Run with -race.
func TestNew_ConcurrentProvidersStayIsolated(t *testing.T) {
	const (
		workers = 8
		calls   = 25
	)
	ctx := context.Background()
	tlsSrv := newAuthServer(t, true)
	plainSrv := newAuthServer(t, false)
	fixtures := []clusterFixture{
		newClusterFixture("conc-a", tlsSrv.srv.URL, true, 201),
		newClusterFixture("conc-b", tlsSrv.srv.URL, true, 202),
		newClusterFixture("conc-c", plainSrv.srv.URL, false, 203),
	}
	cl := newFixtureClient(t, fixtures...)

	var wg sync.WaitGroup
	errs := make(chan error, workers*calls)
	for w := range workers {
		wg.Go(func() {
			for i := range calls {
				f := fixtures[(w+i)%len(fixtures)]
				if err := isRunningVia(ctx, cl, f); err != nil {
					errs <- fmt.Errorf("worker %d call %d (%s): %w", w, i, f.cluster.Name, err)
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	total := 0
	for _, f := range fixtures {
		srv := tlsSrv
		if !f.cluster.Spec.InsecureSkipTLSVerify {
			srv = plainSrv
		}
		got := srv.headersFor(f.vmid)
		total += len(got)
		for _, h := range got {
			if h != f.wantAuth() {
				t.Errorf("%s: request carried Authorization %q, want %q", f.cluster.Name, h, f.wantAuth())
			}
		}
	}
	if total != workers*calls {
		t.Errorf("servers saw %d requests, want %d", total, workers*calls)
	}
	conns := tlsSrv.newConns.Load() + plainSrv.newConns.Load()
	t.Logf("%d concurrent calls opened %d connections", workers*calls, conns)
	// Each worker holds at most one request in flight per server. The
	// transport can finish a dial after the waiting request already took an
	// idle connection, so allow some slack above one connection per worker
	// per server; one connection per call would be 200.
	if limit := 4 * workers; conns > int64(limit) {
		t.Errorf("opened %d connections for %d workers, want at most %d", conns, workers, limit)
	}
}
