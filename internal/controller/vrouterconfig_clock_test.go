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
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// exitedOKProvider reports every exec as exited with code 0.
type exitedOKProvider struct{}

func (exitedOKProvider) IsVMRunning(context.Context) (bool, error) { return true, nil }
func (exitedOKProvider) CheckReady(context.Context) error          { return nil }
func (exitedOKProvider) ExecScript(context.Context, string, string, bool) (int64, error) {
	return 1, nil
}
func (exitedOKProvider) GetExecStatus(context.Context, int64) (*providertypes.ExecStatus, error) {
	return &providertypes.ExecStatus{Exited: true}, nil
}

// The apply time of a successful result comes from the reconciler's clock,
// so a test with a simulated clock sees the time it set.
func TestPollExecStatus_AppliedTimeFromClock(t *testing.T) {
	clock := time.Date(2031, 3, 4, 5, 6, 7, 0, time.UTC)
	started := metav1.NewTime(clock.Add(-time.Minute))
	cfg := &vrouterv1.VRouterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "default", Generation: 1},
		Spec:       vrouterv1.VRouterConfigSpec{TargetRef: vrouterv1.NameRef{Name: "r1"}},
		Status: vrouterv1.VRouterConfigStatus{
			Phase: vrouterv1.PhaseApplying, ObservedGeneration: 1, ExecPID: 7, ExecStartedTime: &started,
		},
	}
	r, cl := newFakeReconciler(t, cfg)
	r.Now = func() time.Time { return clock }

	if _, err := r.pollExecStatus(t.Context(), cfg, exitedOKProvider{}); err != nil {
		t.Fatalf("pollExecStatus: %v", err)
	}
	got := fetchConfig(t, cl, "c1")
	if got.Status.Phase != vrouterv1.PhaseApplied {
		t.Fatalf("phase = %q, want Applied", got.Status.Phase)
	}
	if got.Status.LastAppliedTime == nil || !got.Status.LastAppliedTime.Time.Equal(clock) {
		t.Fatalf("lastAppliedTime = %v, want the reconciler clock %v", got.Status.LastAppliedTime, clock)
	}
}
