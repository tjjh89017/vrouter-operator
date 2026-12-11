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
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider/endpoint"
)

const (
	// RemoteRequestTimeout bounds each API request to a remote cluster. The
	// tenant chooses the server, and a blocked request holds a reconcile
	// worker that other targets need, so a server that never answers must
	// not block it. It matches the Proxmox per-request HTTP timeout.
	RemoteRequestTimeout = 30 * time.Second
	// RemoteExecTimeout bounds each pod exec into a remote virt-launcher pod.
	// Each exec runs one short QGA command, and the same 30s bound as one
	// Proxmox QGA API call applies.
	RemoteExecTimeout = 30 * time.Second
	// RemoteExecOutputLimit bounds the bytes kept from each of stdout and
	// stderr of a remote pod exec, so a hostile server cannot exhaust memory
	// by streaming output until the timeout. The largest legitimate output is
	// one guest-exec-status reply that carries the apply script's base64
	// output, which stays far below this for a router config commit.
	RemoteExecOutputLimit = 1 << 20
	// RemoteClientIdleTTL is how long a cache entry may go unused before a
	// sweep removes it. Every remote VRouterTarget gets its clients at least
	// once per 60s poll, so a target that still exists keeps its entry even
	// when several polls in a row fail before they reach the cache. An entry
	// of a deleted target, or of a Secret reference no target uses any more,
	// goes away instead of staying for the life of the process.
	RemoteClientIdleTTL = 10 * time.Minute
	// RemoteClientSweepInterval is the time between two sweeps for idle
	// entries. Half the idle time removes an unused entry between 10 and 15
	// minutes after its last use, at the cost of one map walk per sweep.
	RemoteClientSweepInterval = RemoteClientIdleTTL / 2
	// RemoteWriteChunk is the number of bytes of the apply transfer per
	// guest-file-write on a remote cluster. A pod exec sends its command in
	// the request URI, and a reverse proxy in front of a remote API server
	// can limit the request line, for example to the 8 KiB of nginx. 4 KiB
	// is 5464 base64 characters; with the query escaping and the longest
	// namespace, pod and VM names the request line stays below 7 KiB.
	RemoteWriteChunk = 4 << 10
)

// RemoteClientCache builds and caches Clients for remote KubeVirt clusters.
// An entry is keyed by the kubeconfig Secret namespace, name and key, and is
// rebuilt when the Secret resourceVersion changes. Start runs a sweep that
// removes entries that no Get used for the idle time. It is safe for
// concurrent use.
type RemoteClientCache struct {
	scheme          *runtime.Scheme
	requestTimeout  time.Duration
	execTimeout     time.Duration
	execOutputLimit int
	idleTTL         time.Duration
	sweepInterval   time.Duration
	now             func() time.Time
	// endpoints gates the requests of every remote client; nil gives no
	// gate.
	endpoints *endpoint.Registry
	mu        sync.Mutex
	entries   map[remoteKey]remoteEntry
}

type remoteKey struct {
	namespace string
	name      string
	key       string
}

type remoteEntry struct {
	resourceVersion string
	clients         Clients
	lastUsed        time.Time
}

// NewRemoteClientCache returns an empty cache. scheme must contain the
// KubeVirt and core/v1 types; the remote controller-runtime client uses it.
func NewRemoteClientCache(scheme *runtime.Scheme) *RemoteClientCache {
	return &RemoteClientCache{
		scheme:          scheme,
		requestTimeout:  RemoteRequestTimeout,
		execTimeout:     RemoteExecTimeout,
		execOutputLimit: RemoteExecOutputLimit,
		idleTTL:         RemoteClientIdleTTL,
		sweepInterval:   RemoteClientSweepInterval,
		now:             time.Now,
		entries:         make(map[remoteKey]remoteEntry),
	}
}

// WithEndpoints makes every remote client that c builds send its requests,
// including the upgrade of a pod exec, through the gate of endpoints, keyed
// by the remote API server. Call it before the first Get.
func (c *RemoteClientCache) WithEndpoints(endpoints *endpoint.Registry) *RemoteClientCache {
	c.endpoints = endpoints
	return c
}

// Get returns Clients for the kubeconfig stored in the Secret ref in namespace.
// reader reads the Secret from the operator's own cluster. The lock covers the
// read, the compare and the build, so a slow reconcile cannot store clients
// built from an older Secret over newer ones; the build makes no network call.
func (c *RemoteClientCache) Get(
	ctx context.Context, reader client.Reader, namespace string, ref vrouterv1.SecretKeyRef,
) (Clients, error) {
	k := remoteKey{namespace: namespace, name: ref.Name, key: ref.Key}
	c.mu.Lock()
	defer c.mu.Unlock()

	secret := &corev1.Secret{}
	if err := reader.Get(ctx, k8stypes.NamespacedName{Namespace: namespace, Name: ref.Name}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			delete(c.entries, k)
		}
		return Clients{}, fmt.Errorf("read kubeconfig secret %s/%s: %w", namespace, ref.Name, err)
	}
	data, ok := secret.Data[ref.Key]
	if !ok || len(data) == 0 {
		return Clients{}, fmt.Errorf("kubeconfig secret %s/%s has no data under key %q", namespace, ref.Name, ref.Key)
	}

	if e, ok := c.entries[k]; ok && e.resourceVersion == secret.ResourceVersion {
		e.lastUsed = c.now()
		c.entries[k] = e
		return e.clients, nil
	}
	clients, err := c.build(data)
	if err != nil {
		return Clients{}, fmt.Errorf("kubeconfig secret %s/%s key %q: %w", namespace, ref.Name, ref.Key, err)
	}
	c.entries[k] = remoteEntry{resourceVersion: secret.ResourceVersion, clients: clients, lastUsed: c.now()}
	return clients, nil
}

// EvictIdle removes the entries that no Get used for the idle time before now,
// and returns how many it removed. It only drops the cache's reference: a
// caller that still holds Clients from a removed entry keeps working clients,
// and the garbage collector frees them after the last caller returns. The
// next Get for the same Secret builds a new entry.
func (c *RemoteClientCache) EvictIdle(now time.Time) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for k, e := range c.entries {
		if now.Sub(e.lastUsed) >= c.idleTTL {
			delete(c.entries, k)
			n++
		}
	}
	return n
}

// Start runs EvictIdle once per sweep interval until ctx is done, and then
// returns nil. It lets the manager run the sweep as a Runnable.
func (c *RemoteClientCache) Start(ctx context.Context) error {
	ticker := time.NewTicker(c.sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			c.EvictIdle(c.now())
		}
	}
}

// NeedLeaderElection returns false, so the sweep runs on every replica. It
// frees memory of its own process and writes nothing to the cluster; on a
// replica that is not the leader the cache stays empty.
func (c *RemoteClientCache) NeedLeaderElection() bool {
	return false
}

func (c *RemoteClientCache) build(data []byte) (Clients, error) {
	restCfg, err := RESTConfigFromKubeconfig(data)
	if err != nil {
		return Clients{}, err
	}
	if c.endpoints == nil {
		restCfg.Timeout = c.requestTimeout
	} else {
		// The gate bounds each request with the same timeout. rest.Config
		// Timeout would also set http.Client.Timeout, whose error drops the
		// *endpoint.UnreachableError of the gate. The kubeconfig cannot set
		// WrapTransport, so nothing is replaced.
		restCfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
			return c.endpoints.WrapTransport(rt, c.requestTimeout)
		}
	}
	cl, err := client.New(restCfg, client.Options{Scheme: c.scheme})
	if err != nil {
		return Clients{}, fmt.Errorf("build remote client: %w", err)
	}
	cs, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return Clients{}, fmt.Errorf("build remote clientset: %w", err)
	}
	clients := Clients{
		Reader: cl, Clientset: cs, RestConfig: restCfg,
		ExecTimeout: c.execTimeout, ExecOutputLimit: c.execOutputLimit,
		WriteChunk: RemoteWriteChunk,
	}
	if c.endpoints != nil {
		server, _, err := rest.DefaultServerUrlFor(restCfg)
		if err != nil {
			return Clients{}, fmt.Errorf("remote API server URL: %w", err)
		}
		clients.Endpoints, clients.EndpointKey = c.endpoints, endpoint.Key(server)
	}
	return clients, nil
}

// RESTConfigFromKubeconfig parses kubeconfig bytes and returns the rest.Config
// of its current-context. It uses no loading rules, so it reads no kubeconfig
// file and no KUBECONFIG or in-cluster settings. It builds the rest.Config from
// a copy that holds only the current context, its cluster and its user, and
// rejects any credential source other than inline data.
func RESTConfigFromKubeconfig(data []byte) (*rest.Config, error) {
	cfg, err := clientcmd.Load(data)
	if err != nil {
		return nil, fmt.Errorf("parse kubeconfig: %w", err)
	}
	minimal, err := currentContextOnly(cfg)
	if err != nil {
		return nil, err
	}
	if err := validateKubeconfig(minimal); err != nil {
		return nil, err
	}
	restCfg, err := clientcmd.NewNonInteractiveClientConfig(
		*minimal, minimal.CurrentContext, &clientcmd.ConfigOverrides{}, nil,
	).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("build rest config from kubeconfig: %w", err)
	}
	if err := assertInlineCredentials(restCfg); err != nil {
		return nil, err
	}
	return restCfg, nil
}

// currentContextOnly returns a new Config that holds only the current
// context, its cluster and its user. Each must be named and exist, so
// clientcmd cannot merge in an entry with an empty name.
func currentContextOnly(cfg *clientcmdapi.Config) (*clientcmdapi.Config, error) {
	name := cfg.CurrentContext
	if name == "" {
		return nil, fmt.Errorf("kubeconfig has no current-context")
	}
	kctx, ok := cfg.Contexts[name]
	if !ok || kctx == nil {
		return nil, fmt.Errorf("kubeconfig current-context %q not found in contexts", name)
	}
	if kctx.Cluster == "" {
		return nil, fmt.Errorf("kubeconfig context %q has no cluster", name)
	}
	cluster, ok := cfg.Clusters[kctx.Cluster]
	if !ok || cluster == nil {
		return nil, fmt.Errorf("kubeconfig cluster %q of context %q not found", kctx.Cluster, name)
	}
	if kctx.AuthInfo == "" {
		return nil, fmt.Errorf("kubeconfig context %q has no user", name)
	}
	user, ok := cfg.AuthInfos[kctx.AuthInfo]
	if !ok || user == nil {
		return nil, fmt.Errorf("kubeconfig user %q of context %q not found", kctx.AuthInfo, name)
	}

	out := clientcmdapi.NewConfig()
	out.CurrentContext = name
	out.Contexts[name] = kctx.DeepCopy()
	out.Clusters[kctx.Cluster] = cluster.DeepCopy()
	out.AuthInfos[kctx.AuthInfo] = user.DeepCopy()
	return out, nil
}

// validateKubeconfig checks the cluster and user of a Config built by
// currentContextOnly. The operator reads the kubeconfig from a tenant Secret,
// so a credential source that runs a binary or reads a file inside the
// operator pod is rejected.
func validateKubeconfig(cfg *clientcmdapi.Config) error {
	kctx := cfg.Contexts[cfg.CurrentContext]
	cluster := cfg.Clusters[kctx.Cluster]
	if cluster.Server == "" {
		return fmt.Errorf("kubeconfig cluster %q has no server", kctx.Cluster)
	}
	if cluster.CertificateAuthority != "" {
		return rejected("clusters", kctx.Cluster, "certificate-authority", "use certificate-authority-data")
	}
	user := cfg.AuthInfos[kctx.AuthInfo]
	switch {
	case user.Exec != nil:
		return rejected("users", kctx.AuthInfo, "exec", "use inline credentials")
	case user.AuthProvider != nil:
		return rejected("users", kctx.AuthInfo, "auth-provider", "use inline credentials")
	case user.TokenFile != "":
		return rejected("users", kctx.AuthInfo, "tokenFile", "use token")
	case user.ClientCertificate != "":
		return rejected("users", kctx.AuthInfo, "client-certificate", "use client-certificate-data")
	case user.ClientKey != "":
		return rejected("users", kctx.AuthInfo, "client-key", "use client-key-data")
	}
	return nil
}

// assertInlineCredentials checks the built rest.Config, so a credential source
// that validateKubeconfig missed still cannot reach the transport.
func assertInlineCredentials(cfg *rest.Config) error {
	switch {
	case cfg.ExecProvider != nil:
		return fmt.Errorf("built rest config has an exec provider")
	case cfg.AuthProvider != nil:
		return fmt.Errorf("built rest config has an auth provider")
	case cfg.BearerTokenFile != "":
		return fmt.Errorf("built rest config has a bearer token file")
	case cfg.CertFile != "":
		return fmt.Errorf("built rest config has a client certificate file")
	case cfg.KeyFile != "":
		return fmt.Errorf("built rest config has a client key file")
	case cfg.CAFile != "":
		return fmt.Errorf("built rest config has a certificate authority file")
	}
	return nil
}

func rejected(section, name, field, hint string) error {
	return fmt.Errorf("kubeconfig %s[%q].%s is not allowed: only inline credentials are accepted (%s)",
		section, name, field, hint)
}
