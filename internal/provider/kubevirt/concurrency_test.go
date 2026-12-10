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
	"sync"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// should let parallel reconciles of the VRouterTarget and VRouterConfig
// controllers, each with its own Provider, share one Clients value from the
// remote client cache: the VMI and pod lookups, the pod execs and their
// output buffers must not interfere. Run it with -race.
func TestProvider_ParallelProvidersShareClients(t *testing.T) {
	const n = 8
	f := &fakeQGA{reply: applyReplies}
	clients := qgaClients(t, f.server(t))

	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			p := New(clients, "vm1", "ns")
			if running, err := p.IsVMRunning(t.Context()); err != nil || !running {
				errs <- fmt.Errorf("provider %d: IsVMRunning = %v, %v", i, running, err)
				return
			}
			pid, err := p.ExecScript(t.Context(), "system { host-name r1 }", "", true)
			if err != nil || pid != 5 {
				errs <- fmt.Errorf("provider %d: ExecScript = %d, %v; want pid 5", i, pid, err)
				return
			}
			if _, err := p.GetExecStatus(t.Context(), pid); err != nil {
				errs <- fmt.Errorf("provider %d: GetExecStatus: %v", i, err)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// should give every parallel caller usable clients while the kubeconfig
// Secret changes, and serve the new server once the change is read.
func TestRemoteClientCache_ParallelGetDuringSecretUpdate(t *testing.T) {
	ctx := t.Context()
	scheme := newRemoteTestScheme(t)
	secret := kubeconfigSecret("https://a.example.com")
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	cache := NewRemoteClientCache(scheme)

	const n = 16
	errs := make(chan error, n+1)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			got, err := cache.Get(ctx, cl, "tenant", remoteRef)
			if err != nil {
				errs <- fmt.Errorf("Get %d: %w", i, err)
				return
			}
			if got.Reader == nil || got.Clientset == nil || got.RestConfig == nil {
				errs <- fmt.Errorf("Get %d returned incomplete clients", i)
				return
			}
			if host := got.RestConfig.Host; host != "https://a.example.com" && host != "https://b.example.com" {
				errs <- fmt.Errorf("Get %d: Host = %q", i, host)
			}
		})
	}
	wg.Go(func() {
		s := kubeconfigSecret("")
		if err := cl.Get(ctx, client.ObjectKeyFromObject(s), s); err != nil {
			errs <- fmt.Errorf("get secret: %w", err)
			return
		}
		s.Data["kubeconfig"] = []byte(kubeconfigYAML("https://b.example.com", "", ""))
		if err := cl.Update(ctx, s); err != nil {
			errs <- fmt.Errorf("update secret: %w", err)
		}
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	got, err := cache.Get(ctx, cl, "tenant", remoteRef)
	if err != nil {
		t.Fatalf("Get after the update: %v", err)
	}
	if got.RestConfig.Host != "https://b.example.com" {
		t.Fatalf("Host = %q after the update, want https://b.example.com", got.RestConfig.Host)
	}
}
