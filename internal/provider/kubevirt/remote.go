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
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// RemoteClientCache builds and caches Clients for remote KubeVirt clusters.
// An entry is keyed by the kubeconfig Secret namespace, name and key, and is
// rebuilt when the Secret resourceVersion changes. It is safe for concurrent use.
type RemoteClientCache struct {
	scheme  *runtime.Scheme
	mu      sync.Mutex
	entries map[remoteKey]remoteEntry
}

type remoteKey struct {
	namespace string
	name      string
	key       string
}

type remoteEntry struct {
	resourceVersion string
	clients         Clients
}

// NewRemoteClientCache returns an empty cache. scheme must contain the
// KubeVirt and core/v1 types; the remote controller-runtime client uses it.
func NewRemoteClientCache(scheme *runtime.Scheme) *RemoteClientCache {
	return &RemoteClientCache{
		scheme:  scheme,
		entries: make(map[remoteKey]remoteEntry),
	}
}

// Get returns Clients for the kubeconfig stored in the Secret ref in namespace.
// reader reads the Secret from the operator's own cluster.
func (c *RemoteClientCache) Get(
	ctx context.Context, reader client.Reader, namespace string, ref vrouterv1.SecretKeyRef,
) (Clients, error) {
	secret := &corev1.Secret{}
	if err := reader.Get(ctx, k8stypes.NamespacedName{Namespace: namespace, Name: ref.Name}, secret); err != nil {
		return Clients{}, fmt.Errorf("read kubeconfig secret %s/%s: %w", namespace, ref.Name, err)
	}
	data, ok := secret.Data[ref.Key]
	if !ok || len(data) == 0 {
		return Clients{}, fmt.Errorf("kubeconfig secret %s/%s has no data under key %q", namespace, ref.Name, ref.Key)
	}

	k := remoteKey{namespace: namespace, name: ref.Name, key: ref.Key}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[k]; ok && e.resourceVersion == secret.ResourceVersion {
		return e.clients, nil
	}
	clients, err := c.build(data)
	if err != nil {
		return Clients{}, fmt.Errorf("kubeconfig secret %s/%s key %q: %w", namespace, ref.Name, ref.Key, err)
	}
	c.entries[k] = remoteEntry{resourceVersion: secret.ResourceVersion, clients: clients}
	return clients, nil
}

func (c *RemoteClientCache) build(data []byte) (Clients, error) {
	restCfg, err := RESTConfigFromKubeconfig(data)
	if err != nil {
		return Clients{}, err
	}
	cl, err := client.New(restCfg, client.Options{Scheme: c.scheme})
	if err != nil {
		return Clients{}, fmt.Errorf("build remote client: %w", err)
	}
	cs, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return Clients{}, fmt.Errorf("build remote clientset: %w", err)
	}
	return Clients{Reader: cl, Clientset: cs, RestConfig: restCfg}, nil
}

// RESTConfigFromKubeconfig parses kubeconfig bytes and returns the rest.Config
// of its current-context. It reads no files and no environment variables, and
// rejects any credential source other than inline data (see validateKubeconfig).
func RESTConfigFromKubeconfig(data []byte) (*rest.Config, error) {
	cfg, err := clientcmd.Load(data)
	if err != nil {
		return nil, fmt.Errorf("parse kubeconfig: %w", err)
	}
	if err := validateKubeconfig(cfg); err != nil {
		return nil, err
	}
	restCfg, err := clientcmd.NewNonInteractiveClientConfig(
		*cfg, cfg.CurrentContext, &clientcmd.ConfigOverrides{}, nil,
	).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("build rest config from kubeconfig: %w", err)
	}
	return restCfg, nil
}

// validateKubeconfig checks the cluster and user of the current-context. The
// operator reads the kubeconfig from a tenant Secret, so a credential source
// that runs a binary or reads a file inside the operator pod is rejected.
func validateKubeconfig(cfg *clientcmdapi.Config) error {
	if cfg.CurrentContext == "" {
		return fmt.Errorf("kubeconfig has no current-context")
	}
	kctx, ok := cfg.Contexts[cfg.CurrentContext]
	if !ok || kctx == nil {
		return fmt.Errorf("kubeconfig current-context %q not found in contexts", cfg.CurrentContext)
	}
	cluster, ok := cfg.Clusters[kctx.Cluster]
	if !ok || cluster == nil {
		return fmt.Errorf("kubeconfig cluster %q of current-context not found", kctx.Cluster)
	}
	if cluster.Server == "" {
		return fmt.Errorf("kubeconfig cluster %q has no server", kctx.Cluster)
	}
	if cluster.CertificateAuthority != "" {
		return rejected("clusters", kctx.Cluster, "certificate-authority", "use certificate-authority-data")
	}
	if kctx.AuthInfo == "" {
		return nil
	}
	user, ok := cfg.AuthInfos[kctx.AuthInfo]
	if !ok || user == nil {
		return fmt.Errorf("kubeconfig user %q of current-context not found", kctx.AuthInfo)
	}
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

func rejected(section, name, field, hint string) error {
	return fmt.Errorf("kubeconfig %s[%q].%s is not allowed: only inline credentials are accepted (%s)",
		section, name, field, hint)
}
