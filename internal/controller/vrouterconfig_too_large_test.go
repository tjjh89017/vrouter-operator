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
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// tooLargeProvider refuses every ExecScript call as too large and counts the
// calls.
type tooLargeProvider struct{ calls int }

func (*tooLargeProvider) IsVMRunning(_ context.Context) (bool, error) { return true, nil }
func (*tooLargeProvider) CheckReady(_ context.Context) error          { return nil }
func (p *tooLargeProvider) ExecScript(_ context.Context, _, _ string, _ bool) (int64, error) {
	p.calls++
	return 0, &providertypes.ScriptTooLargeError{
		Provider: "KubeVirt", Payload: "rendered apply script", Reason: "test limit",
		Size: 120000, Limit: 98238, Unit: "bytes",
	}
}
func (*tooLargeProvider) GetExecStatus(_ context.Context, _ int64) (*providertypes.ExecStatus, error) {
	return nil, nil
}

// should fail a config whose apply script is too large with reason
// ConfigTooLarge, a message that names size, limit and provider, and no
// retry for the same generation.
func TestDispatchOrPoll_ScriptTooLarge_SetsFailedWithoutRetry(t *testing.T) {
	cfg := &vrouterv1.VRouterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "default", Generation: 2},
		Spec:       vrouterv1.VRouterConfigSpec{TargetRef: vrouterv1.NameRef{Name: "r1"}},
		Status:     vrouterv1.VRouterConfigStatus{Phase: vrouterv1.PhasePending, ObservedGeneration: 1},
	}
	r, cl := newFakeReconciler(t, cfg)
	prov := &tooLargeProvider{}
	target := &vrouterv1.VRouterTarget{}
	ctx := context.Background()

	for i := range 2 {
		result, err := r.dispatchOrPoll(ctx, cfg, prov, target)
		if err != nil || result != (ctrl.Result{}) {
			t.Fatalf("dispatchOrPoll %d = %+v, %v; want no requeue and no error", i+1, result, err)
		}
	}
	if prov.calls != 1 {
		t.Errorf("ExecScript calls = %d, want 1 (no retry for the same generation)", prov.calls)
	}

	var got vrouterv1.VRouterConfig
	if err := cl.Get(ctx, k8stypes.NamespacedName{Name: "c1", Namespace: "default"}, &got); err != nil {
		t.Fatalf("get config: %v", err)
	}
	if got.Status.Phase != vrouterv1.PhaseFailed || got.Status.ObservedGeneration != 2 || got.Status.ExecPID != 0 {
		t.Errorf("status = %+v, want phase Failed, observedGeneration 2, no execPID", got.Status)
	}
	cond := findAppliedCondition(got.Status.Conditions)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "ConfigTooLarge" || cond.ObservedGeneration != 2 {
		t.Fatalf("Applied condition = %+v, want False/ConfigTooLarge for generation 2", cond)
	}
	for _, want := range []string{"120000 bytes", "at most 98238 bytes", "KubeVirt"} {
		if !strings.Contains(cond.Message, want) || !strings.Contains(got.Status.Message, want) {
			t.Errorf("message = %q, want it to contain %q", cond.Message, want)
		}
	}
}
