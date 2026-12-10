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

package kubevirt

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	kubevirtv1 "kubevirt.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// kubeconfigYAML returns a single-context kubeconfig. clusterExtra and
// userExtra are extra YAML lines indented under the cluster and user maps.
func kubeconfigYAML(server, clusterExtra, userExtra string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Config
current-context: remote
contexts:
- name: remote
  context:
    cluster: remote
    user: remote
clusters:
- name: remote
  cluster:
    server: %s
%s
users:
- name: remote
  user:
    token: abc
%s
`, server, clusterExtra, userExtra)
}

func TestRESTConfigFromKubeconfig_ValidTargetsServer(t *testing.T) {
	data := kubeconfigYAML("https://remote.example.com:6443",
		"    insecure-skip-tls-verify: true\n    proxy-url: http://proxy.example.com:3128", "")
	cfg, err := RESTConfigFromKubeconfig([]byte(data))
	if err != nil {
		t.Fatalf("RESTConfigFromKubeconfig() error = %v", err)
	}
	if cfg.Host != "https://remote.example.com:6443" {
		t.Fatalf("Host = %q, want the kubeconfig server", cfg.Host)
	}
	if cfg.BearerToken != "abc" {
		t.Fatalf("BearerToken = %q, want the inline token", cfg.BearerToken)
	}
	if !cfg.Insecure {
		t.Fatalf("Insecure = false, want insecure-skip-tls-verify honored")
	}
	if cfg.Proxy == nil {
		t.Fatalf("Proxy = nil, want proxy-url honored")
	}
}

func TestRESTConfigFromKubeconfig_RejectedFields(t *testing.T) {
	const server = "https://remote.example.com:6443"
	tests := []struct {
		name         string
		clusterExtra string
		userExtra    string
		wantField    string
	}{
		{name: "exec", userExtra: "    exec:\n      apiVersion: client.authentication.k8s.io/v1\n      command: /bin/true",
			wantField: "exec"},
		{name: "auth-provider", userExtra: "    auth-provider:\n      name: oidc", wantField: "auth-provider"},
		{name: "tokenFile", userExtra: "    tokenFile: /var/run/secrets/kubernetes.io/serviceaccount/token",
			wantField: "tokenFile"},
		{name: "client-certificate", userExtra: "    client-certificate: /tmp/cert.pem",
			wantField: "client-certificate"},
		{name: "client-key", userExtra: "    client-key: /tmp/key.pem", wantField: "client-key"},
		{name: "certificate-authority", clusterExtra: "    certificate-authority: /tmp/ca.pem",
			wantField: "certificate-authority"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := RESTConfigFromKubeconfig([]byte(kubeconfigYAML(server, tt.clusterExtra, tt.userExtra)))
			if err == nil {
				t.Fatalf("RESTConfigFromKubeconfig() error = nil, want rejection of %s", tt.wantField)
			}
			if !strings.Contains(err.Error(), "."+tt.wantField+" is not allowed") {
				t.Fatalf("error = %q, want it to name the rejected field %q", err.Error(), tt.wantField)
			}
		})
	}
}

func TestRESTConfigFromKubeconfig_Invalid(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		wantErr string
	}{
		{name: "not yaml", data: "{{{", wantErr: "parse kubeconfig"},
		{name: "no current-context", data: "apiVersion: v1\nkind: Config\n", wantErr: "no current-context"},
		{name: "unknown context", data: "apiVersion: v1\nkind: Config\ncurrent-context: missing\n",
			wantErr: `current-context "missing" not found`},
		{name: "empty server", data: kubeconfigYAML(`""`, "", ""), wantErr: "has no server"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := RESTConfigFromKubeconfig([]byte(tt.data))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tt.wantErr)
			}
		})
	}
}

func newRemoteTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("add client-go scheme: %v", err)
	}
	if err := kubevirtv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add kubevirt scheme: %v", err)
	}
	return scheme
}

func kubeconfigSecret(server string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "remote", Namespace: "tenant"},
		Data:       map[string][]byte{"kubeconfig": []byte(kubeconfigYAML(server, "", ""))},
	}
}

var remoteRef = vrouterv1.SecretKeyRef{Name: "remote", Key: "kubeconfig"}

func TestRemoteClientCache_SecretMissing(t *testing.T) {
	scheme := newRemoteTestScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()
	_, err := NewRemoteClientCache(scheme).Get(t.Context(), cl, "tenant", remoteRef)
	if err == nil || !strings.Contains(err.Error(), "read kubeconfig secret tenant/remote") {
		t.Fatalf("error = %v, want a missing-Secret error", err)
	}
}

func TestRemoteClientCache_KeyMissing(t *testing.T) {
	scheme := newRemoteTestScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(kubeconfigSecret("https://a.example.com")).Build()
	ref := vrouterv1.SecretKeyRef{Name: "remote", Key: "other"}
	_, err := NewRemoteClientCache(scheme).Get(t.Context(), cl, "tenant", ref)
	if err == nil || !strings.Contains(err.Error(), `no data under key "other"`) {
		t.Fatalf("error = %v, want a missing-key error", err)
	}
}

func TestRemoteClientCache_InvalidKubeconfig(t *testing.T) {
	scheme := newRemoteTestScheme(t)
	secret := kubeconfigSecret("https://a.example.com")
	secret.Data["kubeconfig"] = []byte(kubeconfigYAML("https://a.example.com", "", "    tokenFile: /etc/token"))
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	_, err := NewRemoteClientCache(scheme).Get(t.Context(), cl, "tenant", remoteRef)
	if err == nil || !strings.Contains(err.Error(), "tokenFile is not allowed") {
		t.Fatalf("error = %v, want the tokenFile rejection", err)
	}
}

func TestRemoteClientCache_ReuseAndRebuild(t *testing.T) {
	ctx := t.Context()
	scheme := newRemoteTestScheme(t)
	secret := kubeconfigSecret("https://a.example.com")
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	cache := NewRemoteClientCache(scheme)

	first, err := cache.Get(ctx, cl, "tenant", remoteRef)
	if err != nil {
		t.Fatalf("first Get() error = %v", err)
	}
	if first.RestConfig.Host != "https://a.example.com" {
		t.Fatalf("Host = %q, want https://a.example.com", first.RestConfig.Host)
	}
	second, err := cache.Get(ctx, cl, "tenant", remoteRef)
	if err != nil {
		t.Fatalf("second Get() error = %v", err)
	}
	if second.RestConfig != first.RestConfig {
		t.Fatalf("second Get() rebuilt clients for an unchanged Secret, want the cached entry")
	}

	if err := cl.Get(ctx, client.ObjectKeyFromObject(secret), secret); err != nil {
		t.Fatalf("get secret: %v", err)
	}
	secret.Data["kubeconfig"] = []byte(kubeconfigYAML("https://b.example.com", "", ""))
	if err := cl.Update(ctx, secret); err != nil {
		t.Fatalf("update secret: %v", err)
	}
	third, err := cache.Get(ctx, cl, "tenant", remoteRef)
	if err != nil {
		t.Fatalf("third Get() error = %v", err)
	}
	if third.RestConfig == first.RestConfig || third.RestConfig.Host != "https://b.example.com" {
		t.Fatalf("Host = %q after Secret update, want rebuilt clients for https://b.example.com", third.RestConfig.Host)
	}
}

// emptyNameUserYAML returns a kubeconfig whose context names no user, plus a
// users entry with an empty name. clientcmd would merge that entry into the
// current context if the context were used as is.
func emptyNameUserYAML(userBody string) string {
	return `apiVersion: v1
kind: Config
current-context: c
clusters:
- name: k
  cluster:
    server: https://remote.example.com:6443
contexts:
- name: c
  context:
    cluster: k
users:
- name: ""
  user:
` + userBody
}

func TestRESTConfigFromKubeconfig_UserRequired(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		wantErr string
	}{
		{
			name: "empty-name user with exec",
			data: emptyNameUserYAML("    exec:\n      apiVersion: client.authentication.k8s.io/v1\n" +
				"      command: /bin/sh\n      interactiveMode: Never\n"),
			wantErr: `context "c" has no user`,
		},
		{
			name:    "empty-name user with tokenFile",
			data:    emptyNameUserYAML("    tokenFile: /var/run/secrets/kubernetes.io/serviceaccount/token\n"),
			wantErr: `context "c" has no user`,
		},
		{
			name: "context without user",
			data: "apiVersion: v1\nkind: Config\ncurrent-context: c\n" +
				"clusters:\n- name: k\n  cluster:\n    server: https://remote.example.com:6443\n" +
				"contexts:\n- name: c\n  context:\n    cluster: k\n",
			wantErr: `context "c" has no user`,
		},
		{
			name: "user name without entry",
			data: "apiVersion: v1\nkind: Config\ncurrent-context: c\n" +
				"clusters:\n- name: k\n  cluster:\n    server: https://remote.example.com:6443\n" +
				"contexts:\n- name: c\n  context:\n    cluster: k\n    user: missing\n",
			wantErr: `user "missing" of context "c" not found`,
		},
		{
			name: "context without cluster",
			data: "apiVersion: v1\nkind: Config\ncurrent-context: c\n" +
				"contexts:\n- name: c\n  context:\n    user: u\n" +
				"users:\n- name: u\n  user:\n    token: abc\n",
			wantErr: `context "c" has no cluster`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := RESTConfigFromKubeconfig([]byte(tt.data))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("RESTConfigFromKubeconfig() = %+v, %v, want error with %q", cfg, err, tt.wantErr)
			}
		})
	}
}

// should accept a forbidden field in an entry that the current context does
// not reference, and keep that entry out of the built config.
func TestRESTConfigFromKubeconfig_UnreferencedEntriesIgnored(t *testing.T) {
	data := kubeconfigYAML("https://remote.example.com:6443", "", "") + `- name: other
  user:
    tokenFile: /var/run/secrets/kubernetes.io/serviceaccount/token
    exec:
      apiVersion: client.authentication.k8s.io/v1
      command: /bin/sh
      interactiveMode: Never
- name: ""
  user:
    tokenFile: /var/run/secrets/kubernetes.io/serviceaccount/token
`
	cfg, err := RESTConfigFromKubeconfig([]byte(data))
	if err != nil {
		t.Fatalf("RESTConfigFromKubeconfig() error = %v", err)
	}
	if cfg.ExecProvider != nil || cfg.BearerTokenFile != "" || cfg.BearerToken != "abc" {
		t.Fatalf("built config = exec %v, tokenFile %q, token %q; want only the current user's inline token",
			cfg.ExecProvider, cfg.BearerTokenFile, cfg.BearerToken)
	}
}

func TestAssertInlineCredentials(t *testing.T) {
	tests := []struct {
		name string
		cfg  rest.Config
	}{
		{name: "exec provider", cfg: rest.Config{ExecProvider: &clientcmdapi.ExecConfig{Command: "x"}}},
		{name: "auth provider", cfg: rest.Config{AuthProvider: &clientcmdapi.AuthProviderConfig{Name: "x"}}},
		{name: "bearer token file", cfg: rest.Config{BearerTokenFile: "/f"}},
		{name: "cert file", cfg: rest.Config{TLSClientConfig: rest.TLSClientConfig{CertFile: "/f"}}},
		{name: "key file", cfg: rest.Config{TLSClientConfig: rest.TLSClientConfig{KeyFile: "/f"}}},
		{name: "ca file", cfg: rest.Config{TLSClientConfig: rest.TLSClientConfig{CAFile: "/f"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := assertInlineCredentials(&tt.cfg); err == nil {
				t.Fatalf("assertInlineCredentials() = nil, want an error for %s", tt.name)
			}
		})
	}
	if err := assertInlineCredentials(&rest.Config{BearerToken: "abc"}); err != nil {
		t.Fatalf("assertInlineCredentials(inline token) = %v, want nil", err)
	}
}

// hangingServer returns a TLS server that accepts each request and never
// answers until the test ends.
func hangingServer(t *testing.T) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	ts := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		close(release)
		ts.Close()
	})
	return ts
}

func hangingClients(t *testing.T, timeout time.Duration) Clients {
	t.Helper()
	ts := hangingServer(t)
	scheme := newRemoteTestScheme(t)
	secret := kubeconfigSecret(ts.URL)
	secret.Data["kubeconfig"] = []byte(kubeconfigYAML(ts.URL, "    insecure-skip-tls-verify: true", ""))
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	cache := NewRemoteClientCache(scheme)
	cache.requestTimeout = timeout
	cache.execTimeout = timeout
	clients, err := cache.Get(t.Context(), cl, "tenant", remoteRef)
	if err != nil {
		t.Fatalf("cache.Get() error = %v", err)
	}
	return clients
}

// should bound a remote API request when the server never answers.
func TestRemoteClients_RequestTimeout(t *testing.T) {
	const timeout = 300 * time.Millisecond
	clients := hangingClients(t, timeout)
	if clients.RestConfig.Timeout != timeout {
		t.Fatalf("RestConfig.Timeout = %v, want %v", clients.RestConfig.Timeout, timeout)
	}
	start := time.Now()
	err := clients.Reader.Get(t.Context(), client.ObjectKey{Namespace: "ns", Name: "vm1"}, &kubevirtv1.VirtualMachineInstance{})
	if err == nil {
		t.Fatalf("VMI Get returned nil error from a server that never answers")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("VMI Get took %v, want it bounded by the %v request timeout", elapsed, timeout)
	}
}

// should bound a remote pod exec, which rest.Config.Timeout does not cover.
func TestRemoteClients_ExecTimeout(t *testing.T) {
	const timeout = 300 * time.Millisecond
	p := New(hangingClients(t, timeout), "vm1", "ns")
	start := time.Now()
	_, _, err := p.execInPod(t.Context(), "ns", "virt-launcher-vm1", "compute", []string{"true"})
	if err == nil {
		t.Fatalf("execInPod returned nil error from a server that never answers")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("execInPod took %v, want it bounded by the %v exec timeout", elapsed, timeout)
	}
}

// should keep separate entries for two keys of one Secret and for one Secret
// name in two namespaces.
func TestRemoteClientCache_SeparateEntries(t *testing.T) {
	ctx := t.Context()
	scheme := newRemoteTestScheme(t)
	tenant := kubeconfigSecret("https://a.example.com")
	tenant.Data["other"] = []byte(kubeconfigYAML("https://b.example.com", "", ""))
	team := kubeconfigSecret("https://c.example.com")
	team.Namespace = "team"
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tenant, team).Build()
	cache := NewRemoteClientCache(scheme)

	cases := []struct {
		namespace, key, wantHost string
	}{
		{namespace: "tenant", key: "kubeconfig", wantHost: "https://a.example.com"},
		{namespace: "tenant", key: "other", wantHost: "https://b.example.com"},
		{namespace: "team", key: "kubeconfig", wantHost: "https://c.example.com"},
	}
	for _, tc := range cases {
		got, err := cache.Get(ctx, cl, tc.namespace, vrouterv1.SecretKeyRef{Name: "remote", Key: tc.key})
		if err != nil {
			t.Fatalf("Get(%s, %s) error = %v", tc.namespace, tc.key, err)
		}
		if got.RestConfig.Host != tc.wantHost {
			t.Fatalf("Get(%s, %s) Host = %q, want %q", tc.namespace, tc.key, got.RestConfig.Host, tc.wantHost)
		}
	}
	if len(cache.entries) != len(cases) {
		t.Fatalf("cache has %d entries, want %d", len(cache.entries), len(cases))
	}
}

// should drop the cached entry when its Secret is deleted.
func TestRemoteClientCache_DeleteOnNotFound(t *testing.T) {
	ctx := t.Context()
	scheme := newRemoteTestScheme(t)
	secret := kubeconfigSecret("https://a.example.com")
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	cache := NewRemoteClientCache(scheme)

	if _, err := cache.Get(ctx, cl, "tenant", remoteRef); err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if len(cache.entries) != 1 {
		t.Fatalf("cache has %d entries after Get, want 1", len(cache.entries))
	}
	if err := cl.Delete(ctx, secret); err != nil {
		t.Fatalf("delete secret: %v", err)
	}
	if _, err := cache.Get(ctx, cl, "tenant", remoteRef); err == nil {
		t.Fatalf("Get() after delete returned nil error")
	}
	if len(cache.entries) != 0 {
		t.Fatalf("cache has %d entries after the Secret was deleted, want 0", len(cache.entries))
	}
}
