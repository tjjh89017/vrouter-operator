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

// Package provider exposes the Provider interface and a factory function for
// creating provider instances. Callers only need to import this package.
package provider

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider/daemon"
	"github.com/tjjh89017/vrouter-operator/internal/provider/endpoint"
	"github.com/tjjh89017/vrouter-operator/internal/provider/kubevirt"
	"github.com/tjjh89017/vrouter-operator/internal/provider/proxmox"
	"github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// Re-export core types so callers only need to import this package.
type Provider = types.Provider
type ExecStatus = types.ExecStatus

// KubeVirtClientCache caches clients for remote KubeVirt clusters that
// VRouterTargets reference through provider.kubevirt.kubeconfig.
type KubeVirtClientCache = kubevirt.RemoteClientCache

// NewKubeVirtClientCache returns an empty KubeVirtClientCache. scheme must
// contain the KubeVirt and core/v1 types.
func NewKubeVirtClientCache(scheme *runtime.Scheme, endpoints *endpoint.Registry) *KubeVirtClientCache {
	return kubevirt.NewRemoteClientCache(scheme).WithEndpoints(endpoints)
}

// Options holds what New needs besides the target and the client.
type Options struct {
	// RestConfig is the manager's config, for the pod exec of a VM in the
	// operator's own cluster.
	RestConfig *rest.Config
	// KubeVirtClients caches the clients of remote KubeVirt clusters; it may
	// be nil only when no target uses a kubeconfig.
	KubeVirtClients *KubeVirtClientCache
	// Endpoints is the shared state of the endpoints that did not answer.
	// The Proxmox provider sends its calls through it; nil gives no gate.
	Endpoints *endpoint.Registry
	// ProxmoxRequestTimeout bounds each Proxmox API request; zero means the
	// default of 30 s.
	ProxmoxRequestTimeout time.Duration
	// EndpointProbes lets the provider probe a held endpoint once its hold
	// is over. Without it, the calls to a held endpoint fail at once until
	// a provider with probes gets an answer from the endpoint. Only the
	// pollers set it, the VRouterTarget and ProxmoxCluster controllers, so
	// the probes of a dead endpoint never hold the VRouterConfig worker.
	EndpointProbes bool
}

// GetProxmoxCluster fetches the ProxmoxCluster referenced by cfg from Kubernetes.
// If cfg.ClusterRef.Namespace is empty, fallbackNamespace is used.
func GetProxmoxCluster(ctx context.Context, cfg *vrouterv1.ProxmoxConfig, fallbackNamespace string, cl client.Client) (*vrouterv1.ProxmoxCluster, error) {
	ref := cfg.ClusterRef
	ns := ref.Namespace
	if ns == "" {
		ns = fallbackNamespace
	}
	var cluster vrouterv1.ProxmoxCluster
	if err := cl.Get(ctx, k8stypes.NamespacedName{Name: ref.Name, Namespace: ns}, &cluster); err != nil {
		return nil, fmt.Errorf("get ProxmoxCluster %s/%s: %w", ns, ref.Name, err)
	}
	return &cluster, nil
}

// New creates a Provider from the VRouterTarget's ProviderConfig.
// For the Proxmox provider it fetches the referenced ProxmoxCluster and uses
// target.Status.ProxmoxNode as the cached node to avoid redundant API calls.
// For the KubeVirt provider with provider.kubevirt.kubeconfig set, it gets the
// remote cluster clients from opts.KubeVirtClients.
func New(ctx context.Context, target *vrouterv1.VRouterTarget, cl client.Client, opts Options) (Provider, error) {
	cfg := target.Spec.Provider
	switch cfg.Type {
	case vrouterv1.ProviderProxmox:
		if cfg.Proxmox == nil {
			return nil, fmt.Errorf("provider.proxmox must be set when type is proxmox")
		}
		cluster, err := GetProxmoxCluster(ctx, cfg.Proxmox, target.Namespace, cl)
		if err != nil {
			return nil, err
		}
		httpClient := proxmox.GatedHTTPClient(cluster.Spec.InsecureSkipTLSVerify, opts.Endpoints, opts.ProxmoxRequestTimeout)
		p, err := proxmox.New(ctx, cfg.Proxmox, cluster, target.Status.ProxmoxNode, cl, httpClient)
		if err != nil {
			return nil, err
		}
		if !opts.EndpointProbes {
			p.WithoutEndpointProbes()
		}
		return p, nil

	case vrouterv1.ProviderVRouterDaemon:
		if cfg.Daemon == nil {
			return nil, fmt.Errorf("provider.daemon must be set when type is vrouter-daemon")
		}
		p, err := daemon.New(cfg.Daemon, opts.Endpoints)
		if err != nil {
			return nil, err
		}
		if !opts.EndpointProbes {
			p.WithoutEndpointProbes()
		}
		return p, nil

	default: // kubevirt (default)
		if cfg.KubeVirt == nil {
			return nil, fmt.Errorf("provider.kubevirt must be set when type is kubevirt")
		}
		// provider.kubevirt.namespace is optional and defaults to the
		// VRouterTarget's own namespace. Without this
		// fallback the provider would look up the VMI in the empty
		// namespace, get NotFound, and silently treat the VM as stopped.
		ns := cfg.KubeVirt.Namespace
		if ns == "" {
			ns = target.Namespace
		}
		// Without a kubeconfig the operator reaches the VM with its own
		// cluster-wide permission, so a VM in another namespace would let a
		// user of one namespace run the apply script as root in a VM of
		// another. The webhook rejects such a target; this also stops one
		// that was admitted before that rule or with the webhooks off.
		if cfg.KubeVirt.Kubeconfig == nil && ns != target.Namespace {
			return nil, fmt.Errorf("%w: provider.kubevirt.namespace %q differs from the namespace %q of the VRouterTarget; "+
				"without kubeconfig the VM must be in the namespace of the VRouterTarget: "+
				"move the VRouterTarget into the namespace of the VM, or remove provider.kubevirt.namespace",
				types.ErrInvalidTarget, ns, target.Namespace)
		}
		clients, err := kubeVirtClients(ctx, target, cl, opts.RestConfig, opts.KubeVirtClients)
		if err != nil {
			return nil, err
		}
		p := kubevirt.New(clients, cfg.KubeVirt.Name, ns)
		if !opts.EndpointProbes {
			p.WithoutEndpointProbes()
		}
		return p, nil
	}
}

// kubeVirtClients returns the clients for the cluster that runs the target's
// VM: the remote cluster named by provider.kubevirt.kubeconfig, or the local
// cluster when kubeconfig is nil.
func kubeVirtClients(
	ctx context.Context, target *vrouterv1.VRouterTarget, cl client.Client, restCfg *rest.Config,
	kvCache *KubeVirtClientCache,
) (kubevirt.Clients, error) {
	kc := target.Spec.Provider.KubeVirt.Kubeconfig
	if kc == nil {
		clients, err := kubevirt.LocalClients(cl, restCfg)
		clients.ExecTimeout = kubevirt.LocalExecTimeout
		return clients, err
	}
	if kvCache == nil {
		return kubevirt.Clients{}, fmt.Errorf("provider.kubevirt.kubeconfig is set but no remote client cache is configured")
	}
	return kvCache.Get(ctx, cl, target.Namespace, kc.SecretRef)
}
