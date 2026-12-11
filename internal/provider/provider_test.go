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

package provider

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	kubevirtv1 "kubevirt.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider/endpoint"
	"github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := vrouterv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add vrouterv1 to scheme: %v", err)
	}
	if err := kubevirtv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add kubevirtv1 to scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 to scheme: %v", err)
	}
	return scheme
}

func runningVMI(name, namespace string) *kubevirtv1.VirtualMachineInstance {
	return &kubevirtv1.VirtualMachineInstance{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Status:     kubevirtv1.VirtualMachineInstanceStatus{Phase: kubevirtv1.Running},
	}
}

// should default the KubeVirt namespace to the VRouterTarget's own namespace
// when provider.kubevirt.namespace is omitted, so the provider looks up the
// VMI in the correct namespace instead of the empty string.
func TestNew_KubeVirtNamespaceDefaultsToTargetNamespace(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme(t)

	// The VMI lives in "foo", the same namespace as the VRouterTarget.
	vmi := runningVMI("vm1", "foo")
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(vmi).Build()

	target := &vrouterv1.VRouterTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "target1", Namespace: "foo"},
		Spec: vrouterv1.VRouterTargetSpec{
			Provider: vrouterv1.ProviderConfig{
				Type:     vrouterv1.ProviderType("kubevirt"),
				KubeVirt: &vrouterv1.KubeVirtConfig{Name: "vm1"}, // Namespace intentionally omitted
			},
		},
	}

	p, err := New(ctx, target, cl, Options{RestConfig: &rest.Config{}})
	if err != nil {
		t.Fatalf("New() returned error: %v", err)
	}

	running, err := p.IsVMRunning(ctx)
	if err != nil {
		t.Fatalf("IsVMRunning() returned error: %v", err)
	}
	if !running {
		t.Fatalf("IsVMRunning() = false, want true (namespace should default to target namespace %q, not empty string)", target.Namespace)
	}
}

// should refuse an in-cluster KubeVirt target whose provider.kubevirt.namespace
// names another namespace than the target's own, before any call reaches a
// VM: the operator would run the apply script as root in a VM of a namespace
// that the author of the target may not control. The webhook rejects such a
// target, but one admitted before that rule, or with the webhooks off, still
// reaches here.
func TestNew_KubeVirtInClusterOtherNamespaceIsRefused(t *testing.T) {
	ctx := context.Background()
	cl := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(runningVMI("vm1", "bar")).Build()
	target := &vrouterv1.VRouterTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "target1", Namespace: "foo"},
		Spec: vrouterv1.VRouterTargetSpec{
			Provider: vrouterv1.ProviderConfig{
				Type:     vrouterv1.ProviderType("kubevirt"),
				KubeVirt: &vrouterv1.KubeVirtConfig{Name: "vm1", Namespace: "bar"},
			},
		},
	}

	p, err := New(ctx, target, cl, Options{RestConfig: &rest.Config{}})
	if err == nil {
		t.Fatalf("New() = %T, nil; want an error for the namespace %q", p, "bar")
	}
	if !errors.Is(err, types.ErrInvalidTarget) || !strings.Contains(err.Error(), `"bar"`) || !strings.Contains(err.Error(), `"foo"`) ||
		!strings.Contains(err.Error(), "move the VRouterTarget into the namespace of the VM, or remove provider.kubevirt.namespace") {
		t.Fatalf("New() error = %v; want ErrInvalidTarget that names both namespaces and the remedy", err)
	}
}

// should accept an in-cluster KubeVirt target whose provider.kubevirt.namespace
// is set to the target's own namespace.
func TestNew_KubeVirtInClusterOwnNamespaceIsAccepted(t *testing.T) {
	ctx := context.Background()
	cl := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(runningVMI("vm1", "foo")).Build()
	target := &vrouterv1.VRouterTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "target1", Namespace: "foo"},
		Spec: vrouterv1.VRouterTargetSpec{
			Provider: vrouterv1.ProviderConfig{
				Type:     vrouterv1.ProviderType("kubevirt"),
				KubeVirt: &vrouterv1.KubeVirtConfig{Name: "vm1", Namespace: "foo"},
			},
		},
	}

	p, err := New(ctx, target, cl, Options{RestConfig: &rest.Config{}})
	if err != nil {
		t.Fatalf("New() returned error: %v", err)
	}
	if running, err := p.IsVMRunning(ctx); err != nil || !running {
		t.Fatalf("IsVMRunning() = %v, %v; want true, nil", running, err)
	}
}

// TestNew_NilSubConfigs_Errors is a table test over the factory's three
// "sub-config must be set when type is X" guard clauses. These are the
// factory's own defense in depth: the webhook (validateProviderConfig)
// should already reject a nil sub-config at admission, but New() must not
// silently proceed to a nil-pointer dereference if that ever regresses or a
// resource is constructed directly (e.g. from a test or a future internal
// caller) bypassing admission.
func TestNew_NilSubConfigs_Errors(t *testing.T) {
	tests := []struct {
		name        string
		provider    vrouterv1.ProviderType
		wantErrText string
	}{
		{name: "kubevirt nil sub-config", provider: vrouterv1.ProviderKubeVirt, wantErrText: "provider.kubevirt must be set"},
		{name: "proxmox nil sub-config", provider: vrouterv1.ProviderProxmox, wantErrText: "provider.proxmox must be set"},
		{name: "daemon nil sub-config", provider: vrouterv1.ProviderVRouterDaemon, wantErrText: "provider.daemon must be set"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := newTestScheme(t)
			cl := fake.NewClientBuilder().WithScheme(scheme).Build()
			target := &vrouterv1.VRouterTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "target1", Namespace: "default"},
				Spec:       vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{Type: tt.provider}},
			}

			_, err := New(context.Background(), target, cl, Options{RestConfig: &rest.Config{}})
			if err == nil {
				t.Fatalf("New() returned nil error, want an error for a nil %s sub-config", tt.provider)
			}
			if !strings.Contains(err.Error(), tt.wantErrText) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tt.wantErrText)
			}
		})
	}
}

// TestNew_ProxmoxClusterRefNotFound_ErrorsBeforeConstruction verifies that a
// dangling provider.proxmox.clusterRef (referencing a ProxmoxCluster that
// does not exist) is surfaced as a clear error rather than a nil-pointer
// dereference or an opaque failure deep inside proxmox.New.
func TestNew_ProxmoxClusterRefNotFound_ErrorsBeforeConstruction(t *testing.T) {
	scheme := newTestScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()
	target := &vrouterv1.VRouterTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "target1", Namespace: "default"},
		Spec: vrouterv1.VRouterTargetSpec{
			Provider: vrouterv1.ProviderConfig{
				Type:    vrouterv1.ProviderProxmox,
				Proxmox: &vrouterv1.ProxmoxConfig{VMID: 100, ClusterRef: vrouterv1.NameRef{Name: "does-not-exist"}},
			},
		},
	}

	_, err := New(context.Background(), target, cl, Options{RestConfig: &rest.Config{}})
	if err == nil {
		t.Fatalf("New() returned nil error, want an error for a dangling clusterRef")
	}
	if !strings.Contains(err.Error(), "does-not-exist") {
		t.Fatalf("error = %q, want it to name the missing ProxmoxCluster", err.Error())
	}
}

// TestNew_ProxmoxValidConfig_ConstructsProvider verifies the success path of
// the Proxmox branch end-to-end: it resolves the referenced ProxmoxCluster,
// reads its credentials Secret, and passes target.Status.ProxmoxNode through
// as the provider's cached node (avoiding a redundant cluster/resources
// lookup on first use).
func TestNew_ProxmoxValidConfig_ConstructsProvider(t *testing.T) {
	scheme := newTestScheme(t)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "pve-creds", Namespace: "default"},
		Data: map[string][]byte{
			"api-token-id":     []byte("user@pve!token"),
			"api-token-secret": []byte("secret"),
		},
	}
	cluster := &vrouterv1.ProxmoxCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster1", Namespace: "default"},
		Spec: vrouterv1.ProxmoxClusterSpec{
			Endpoints:      []string{"https://pve.example.com:8006"},
			CredentialsRef: vrouterv1.SecretReference{Name: "pve-creds"},
		},
	}
	target := &vrouterv1.VRouterTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "target1", Namespace: "default"},
		Spec: vrouterv1.VRouterTargetSpec{
			Provider: vrouterv1.ProviderConfig{
				Type:    vrouterv1.ProviderProxmox,
				Proxmox: &vrouterv1.ProxmoxConfig{VMID: 100, ClusterRef: vrouterv1.NameRef{Name: "cluster1"}},
			},
		},
		Status: vrouterv1.VRouterTargetStatus{ProxmoxNode: "nodeA"},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret, cluster).Build()

	p, err := New(context.Background(), target, cl, Options{RestConfig: &rest.Config{}})
	if err != nil {
		t.Fatalf("New() returned error: %v", err)
	}
	if p == nil {
		t.Fatalf("New() returned a nil Provider with a nil error")
	}
}

// TestNew_DaemonValidConfig_ConstructsProvider verifies the vrouter-daemon
// branch dispatches to daemon.New with the given config. grpc.NewClient
// connects lazily, so this does not require a live daemon endpoint.
func TestNew_DaemonValidConfig_ConstructsProvider(t *testing.T) {
	scheme := newTestScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()
	target := &vrouterv1.VRouterTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "target1", Namespace: "default"},
		Spec: vrouterv1.VRouterTargetSpec{
			Provider: vrouterv1.ProviderConfig{
				Type:   vrouterv1.ProviderVRouterDaemon,
				Daemon: &vrouterv1.DaemonConfig{Address: "vrouter-daemon.default.svc:9090", AgentID: "agent-1"},
			},
		},
	}

	p, err := New(context.Background(), target, cl, Options{RestConfig: &rest.Config{}})
	if err != nil {
		t.Fatalf("New() returned error: %v", err)
	}
	if p == nil {
		t.Fatalf("New() returned a nil Provider with a nil error")
	}
}

func remoteKubeVirtTarget() *vrouterv1.VRouterTarget {
	return &vrouterv1.VRouterTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "target1", Namespace: "foo"},
		Spec: vrouterv1.VRouterTargetSpec{
			Provider: vrouterv1.ProviderConfig{
				Type: vrouterv1.ProviderKubeVirt,
				KubeVirt: &vrouterv1.KubeVirtConfig{Name: "router", Kubeconfig: &vrouterv1.KubeconfigRef{
					SecretRef: vrouterv1.SecretKeyRef{Name: "remote", Key: "kubeconfig"},
				}},
			},
		},
	}
}

const remoteKubeconfig = `apiVersion: v1
kind: Config
current-context: remote
contexts:
- name: remote
  context: {cluster: remote, user: remote}
clusters:
- name: remote
  cluster: {server: "https://remote.example.com:6443"}
users:
- name: remote
  user: {token: abc}
`

// should fail closed when a target sets kubeconfig but the caller passes no
// remote client cache, instead of silently using the local cluster.
func TestNew_KubeVirtKubeconfigWithoutCache_Errors(t *testing.T) {
	scheme := newTestScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()
	_, err := New(context.Background(), remoteKubeVirtTarget(), cl, Options{RestConfig: &rest.Config{}})
	if err == nil || !strings.Contains(err.Error(), "no remote client cache") {
		t.Fatalf("error = %v, want a missing-cache error", err)
	}
}

// should read the kubeconfig Secret from the target's namespace and build
// clients for the remote server named in it, not for the local cluster.
func TestKubeVirtClients_KubeconfigTargetsRemoteServer(t *testing.T) {
	scheme := newTestScheme(t)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "remote", Namespace: "foo"},
		Data:       map[string][]byte{"kubeconfig": []byte(remoteKubeconfig)},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret, runningVMI("router", "foo")).Build()
	target := remoteKubeVirtTarget()
	// A namespace of the remote cluster, which the kubeconfig's identity
	// limits, so it may differ from the target's own.
	target.Spec.Provider.KubeVirt.Namespace = "vms"
	local := &rest.Config{Host: "https://local.example.com"}

	clients, err := kubeVirtClients(context.Background(), target, cl, local, NewKubeVirtClientCache(scheme, nil))
	if err != nil {
		t.Fatalf("kubeVirtClients() error = %v", err)
	}
	if clients.RestConfig.Host != "https://remote.example.com:6443" {
		t.Fatalf("Host = %q, want the remote kubeconfig server", clients.RestConfig.Host)
	}
	if clients.Reader == cl {
		t.Fatalf("Reader is the local client, want a remote client")
	}

	if _, err := New(context.Background(), target, cl, Options{RestConfig: local, KubeVirtClients: NewKubeVirtClientCache(scheme, nil)}); err != nil {
		t.Fatalf("New() error = %v", err)
	}
}

// should not fall back to the local cluster when the kubeconfig Secret is
// missing, even if a local VMI with the same name exists.
func TestNew_KubeVirtKubeconfigSecretMissing_Errors(t *testing.T) {
	scheme := newTestScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(runningVMI("router", "foo")).Build()
	_, err := New(context.Background(), remoteKubeVirtTarget(), cl,
		Options{RestConfig: &rest.Config{}, KubeVirtClients: NewKubeVirtClientCache(scheme, nil)})
	if err == nil || !strings.Contains(err.Error(), "read kubeconfig secret foo/remote") {
		t.Fatalf("error = %v, want a missing-Secret error", err)
	}
}

// refusedAddr returns a 127.0.0.1 address that refuses connections.
func refusedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// should build the providers of every type so that they do not probe a held
// endpoint unless Options.EndpointProbes is set: after the hold, a provider
// of a config still fails at once without a request, and a provider of a
// poll sends the probe.
func TestNew_EndpointProbesOption(t *testing.T) {
	scheme := newTestScheme(t)
	targets := map[string]func(addr string) (*vrouterv1.VRouterTarget, []client.Object){
		"daemon": func(addr string) (*vrouterv1.VRouterTarget, []client.Object) {
			return &vrouterv1.VRouterTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "target1", Namespace: "default"},
				Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
					Type:   vrouterv1.ProviderVRouterDaemon,
					Daemon: &vrouterv1.DaemonConfig{Address: addr, AgentID: "agent-1"},
				}},
			}, nil
		},
		"proxmox": func(addr string) (*vrouterv1.VRouterTarget, []client.Object) {
			target := &vrouterv1.VRouterTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "target1", Namespace: "default"},
				Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
					Type:    vrouterv1.ProviderProxmox,
					Proxmox: &vrouterv1.ProxmoxConfig{VMID: 100, ClusterRef: vrouterv1.NameRef{Name: "cluster1"}},
				}},
				Status: vrouterv1.VRouterTargetStatus{ProxmoxNode: "nodeA"},
			}
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "pve-creds", Namespace: "default"},
				Data:       map[string][]byte{"api-token-id": []byte("id"), "api-token-secret": []byte("secret")},
			}
			cluster := &vrouterv1.ProxmoxCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster1", Namespace: "default"},
				Spec: vrouterv1.ProxmoxClusterSpec{Endpoints: []string{"http://" + addr},
					CredentialsRef: vrouterv1.SecretReference{Name: "pve-creds"}},
			}
			return target, []client.Object{secret, cluster}
		},
	}
	for name, build := range targets {
		for _, probes := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s probes=%v", name, probes), func(t *testing.T) {
				now := time.Now()
				reg := endpoint.NewRegistry(endpoint.Options{Now: func() time.Time { return now }})
				target, objs := build(refusedAddr(t))
				cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
				p, err := New(context.Background(), target, cl, Options{Endpoints: reg, EndpointProbes: probes})
				if err != nil {
					t.Fatal(err)
				}
				var u *endpoint.UnreachableError
				if _, err := p.IsVMRunning(context.Background()); !errors.As(err, &u) || u.Skipped() {
					t.Fatalf("first call: %v, want an unreachable error of a sent call", err)
				}
				now = now.Add(endpoint.HoldMax)
				_, err = p.IsVMRunning(context.Background())
				if !errors.As(err, &u) {
					t.Fatalf("call after the hold: %v, want unreachable", err)
				}
				if u.Skipped() == probes {
					t.Fatalf("call after the hold with EndpointProbes=%v: skipped %v, want %v", probes, u.Skipped(), !probes)
				}
			})
		}
	}
}
