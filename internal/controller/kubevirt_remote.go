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
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// isRemoteKubeVirt reports whether the target's VM runs in a remote KubeVirt
// cluster. The local VMI watches do not see such a VM.
func isRemoteKubeVirt(target *vrouterv1.VRouterTarget) bool {
	kv := target.Spec.Provider.KubeVirt
	return kv != nil && kv.Kubeconfig != nil
}

// isLocalKubeVirt reports whether the target's VM runs in the operator's
// own cluster, where a VMI watch sees its start and stop.
func isLocalKubeVirt(target *vrouterv1.VRouterTarget) bool {
	kv := target.Spec.Provider.KubeVirt
	return target.Spec.Provider.Type != vrouterv1.ProviderProxmox &&
		target.Spec.Provider.Type != vrouterv1.ProviderVRouterDaemon && kv != nil && kv.Kubeconfig == nil
}

// localKubeVirtVMIMatches reports whether a local VMI event with the given
// name and namespace concerns the target. Remote targets never match.
func localKubeVirtVMIMatches(target *vrouterv1.VRouterTarget, vmiName, vmiNS string) bool {
	kv := target.Spec.Provider.KubeVirt
	if kv == nil || kv.Kubeconfig != nil {
		return false
	}
	ns := kv.Namespace
	if ns == "" {
		ns = target.Namespace
	}
	return kv.Name == vmiName && ns == vmiNS
}

// targetsForKubeconfigSecret lists the VRouterTargets in the Secret's
// namespace whose provider.kubevirt.kubeconfig references that Secret.
func targetsForKubeconfigSecret(ctx context.Context, reader client.Reader, secret client.Object) []vrouterv1.VRouterTarget {
	var list vrouterv1.VRouterTargetList
	if err := reader.List(ctx, &list, client.InNamespace(secret.GetNamespace())); err != nil {
		return nil
	}
	var out []vrouterv1.VRouterTarget
	for i := range list.Items {
		t := &list.Items[i]
		if isRemoteKubeVirt(t) && t.Spec.Provider.KubeVirt.Kubeconfig.SecretRef.Name == secret.GetName() {
			out = append(out, *t)
		}
	}
	return out
}

// kubeconfigRecheck is the wait before a reconcile reads a kubeconfig Secret
// again when the cache that the provider reads it from has not yet caught
// up with the Secret event that queued the reconcile. The two caches are
// fed by two watches of the same API server, so the gap is short.
const kubeconfigRecheck = 500 * time.Millisecond

// kubeconfigEventMaxAge bounds how long a recorded Secret event can hold
// reconciles back. A cache that has not caught up by then is not waited
// for: the provider reads what it has, as before. The check compares
// resourceVersions for equality only, because they are opaque strings; a
// typed cache that is already ahead of the recorded event therefore also
// waits, and this bound limits that worst case to one wait of this length
// per Secret change.
const kubeconfigEventMaxAge = 30 * time.Second

// kubeconfigEvents records the resourceVersion of the last event of each
// kubeconfig Secret that a remote KubeVirt target references. The Secret
// watch of the controllers sees only metadata, from its own informer; the
// remote client cache of the provider reads the whole Secret through the
// typed cache of the manager client, a second informer that can be behind
// the first. A reconcile queued by the event could then build its clients
// from the old kubeconfig, and no later event would correct it. The zero
// value is ready to use.
type kubeconfigEvents struct {
	mu   sync.Mutex
	seen map[k8stypes.NamespacedName]kubeconfigEvent
}

type kubeconfigEvent struct {
	resourceVersion string
	at              time.Time
}

// record stores the resourceVersion of a Secret event.
func (e *kubeconfigEvents) record(secret client.Object, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.seen == nil {
		e.seen = make(map[k8stypes.NamespacedName]kubeconfigEvent)
	}
	e.seen[client.ObjectKeyFromObject(secret)] = kubeconfigEvent{resourceVersion: secret.GetResourceVersion(), at: now}
}

// behind reports whether reader still holds an older copy of the kubeconfig
// Secret of target than the last event showed. A read error is not a lag:
// the provider reads the Secret again and reports the error. When the copy
// matches the event, or the event is older than kubeconfigEventMaxAge, the
// record is dropped.
func (e *kubeconfigEvents) behind(ctx context.Context, reader client.Reader, target *vrouterv1.VRouterTarget,
	now time.Time) bool {
	if !isRemoteKubeVirt(target) {
		return false
	}
	key := k8stypes.NamespacedName{Namespace: target.Namespace, Name: target.Spec.Provider.KubeVirt.Kubeconfig.SecretRef.Name}
	e.mu.Lock()
	ev, ok := e.seen[key]
	e.mu.Unlock()
	if !ok {
		return false
	}
	var secret corev1.Secret
	if err := reader.Get(ctx, key, &secret); err == nil && secret.ResourceVersion != ev.resourceVersion &&
		now.Sub(ev.at) < kubeconfigEventMaxAge {
		return true
	}
	e.mu.Lock()
	if e.seen[key] == ev {
		delete(e.seen, key)
	}
	e.mu.Unlock()
	return false
}
