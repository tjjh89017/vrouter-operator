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
	"fmt"
	"sync"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

func TestProviderControllerOptions_MaxConcurrentReconciles(t *testing.T) {
	if got := providerControllerOptions().MaxConcurrentReconciles; got != 4 {
		t.Fatalf("MaxConcurrentReconciles = %d, want 4", got)
	}
}

// fakePerConfigProvider dispatches with a fixed pid and reports that pid as
// exited with exit code 0 and the pid in stdout.
type fakePerConfigProvider struct {
	pid int64
}

func (fakePerConfigProvider) IsVMRunning(_ context.Context) (bool, error) { return true, nil }
func (fakePerConfigProvider) CheckReady(_ context.Context) error          { return nil }
func (p fakePerConfigProvider) ExecScript(_ context.Context, _, _ string, _ bool) (int64, error) {
	return p.pid, nil
}
func (p fakePerConfigProvider) GetExecStatus(_ context.Context, pid int64) (*providertypes.ExecStatus, error) {
	if pid != p.pid {
		return nil, fmt.Errorf("pid %d polled on the provider of pid %d", pid, p.pid)
	}
	return &providertypes.ExecStatus{Exited: true, Stdout: fmt.Sprint(pid)}, nil
}

// TestCheckReadyAndDispatch_ConcurrentConfigs runs the dispatch and the poll
// of many configs in parallel on one shared reconciler, as the controller
// workers do. Run it with -race. Each config must reach Applied with its own
// pid and must not see the state of another config.
func TestCheckReadyAndDispatch_ConcurrentConfigs(t *testing.T) {
	const n = 3 * maxConcurrentReconciles
	target := &vrouterv1.VRouterTarget{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "default"}}

	objs := make([]client.Object, 0, n)
	for i := range n {
		objs = append(objs, &vrouterv1.VRouterConfig{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("c%d", i), Namespace: "default", Generation: 1},
			Spec: vrouterv1.VRouterConfigSpec{
				TargetRef: vrouterv1.NameRef{Name: "r1"},
				Config:    fmt.Sprintf("set system host-name c%d", i),
			},
		})
	}
	r, cl := newFakeReconciler(t, objs...)

	ctx := context.Background()
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			key := k8stypes.NamespacedName{Name: fmt.Sprintf("c%d", i), Namespace: "default"}
			prov := fakePerConfigProvider{pid: int64(1000 + i)}
			// The first pass dispatches, the second polls the exited script.
			for pass := range 2 {
				var cfg vrouterv1.VRouterConfig
				if err := cl.Get(ctx, key, &cfg); err != nil {
					errs <- fmt.Errorf("%s pass %d: get: %w", key.Name, pass, err)
					return
				}
				if _, err := r.checkReadyAndDispatch(ctx, &cfg, prov, target); err != nil {
					errs <- fmt.Errorf("%s pass %d: %w", key.Name, pass, err)
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	for i := range n {
		var got vrouterv1.VRouterConfig
		key := k8stypes.NamespacedName{Name: fmt.Sprintf("c%d", i), Namespace: "default"}
		if err := cl.Get(ctx, key, &got); err != nil {
			t.Fatalf("get %s: %v", key.Name, err)
		}
		if got.Status.Phase != vrouterv1.PhaseApplied {
			t.Errorf("%s: phase = %q, want %q (message %q)", key.Name, got.Status.Phase, vrouterv1.PhaseApplied, got.Status.Message)
		}
		if got.Status.ExecPID != 0 {
			t.Errorf("%s: execPID = %d, want 0", key.Name, got.Status.ExecPID)
		}
		if got.Status.ObservedGeneration != 1 {
			t.Errorf("%s: observedGeneration = %d, want 1", key.Name, got.Status.ObservedGeneration)
		}
	}
}
