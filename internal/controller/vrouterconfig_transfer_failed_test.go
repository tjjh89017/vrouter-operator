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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// should end a start of the apply transfer that did not run the script as
// Failed with reason TransferFailed and a message that names the case and
// carries the stderr of the tool, and keep a configuration command that
// exits 97 without a marker a ConfigFailed run. Neither is retried.
func TestPollExecStatus_TransferFailure_SetsTransferFailed(t *testing.T) {
	const toolErr = "gzip: stdin: unexpected end of file"
	cases := map[string]struct {
		stderr     string
		wantReason string
		wantMsg    string
	}{
		"rebuild failed": {
			stderr:     toolErr + "\n" + providertypes.TransferRebuildFailedMarker + "\n",
			wantReason: reasonTransferFailed,
			wantMsg: "apply transfer failed: the guest could not rebuild the apply script from the transferred parts; " +
				"the apply script did not run; exitCode=97 stderr=" + toolErr + "\n" + providertypes.TransferRebuildFailedMarker,
		},
		"sum mismatch": {
			stderr:     providertypes.TransferMismatchMarker + "\n",
			wantReason: reasonTransferFailed,
			wantMsg: "apply transfer failed: the apply script rebuilt in the guest does not match the sha256 that the " +
				"operator sent; the apply script did not run; exitCode=97 stderr=" + providertypes.TransferMismatchMarker,
		},
		"user command exits 97": {
			stderr:     "custom check failed\n",
			wantReason: "ConfigFailed",
			wantMsg:    "exitCode=97 stderr=custom check failed",
		},
		"marker inside another line": {
			stderr:     "echo " + providertypes.TransferMismatchMarker + "\n",
			wantReason: "ConfigFailed",
			wantMsg:    "exitCode=97 stderr=echo " + providertypes.TransferMismatchMarker,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := &vrouterv1.VRouterConfig{
				ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "default", Generation: 1},
				Spec:       vrouterv1.VRouterConfigSpec{TargetRef: vrouterv1.NameRef{Name: "r1"}, Config: "x"},
				Status: vrouterv1.VRouterConfigStatus{
					Phase: vrouterv1.PhaseApplying, ExecPID: 42, ObservedGeneration: 1,
				},
			}
			r, cl := newFakeReconciler(t, cfg)
			prov := fakeOutputProvider{exitCode: providertypes.TransferFailedExitCode, stderr: tc.stderr}
			res, err := r.pollExecStatus(context.Background(), cfg, prov)
			if err != nil {
				t.Fatalf("pollExecStatus returned error: %v", err)
			}
			if res.RequeueAfter != 0 {
				t.Errorf("result = %+v, want no retry", res)
			}
			var got vrouterv1.VRouterConfig
			if err := cl.Get(context.Background(), k8stypes.NamespacedName{Name: "c1", Namespace: "default"}, &got); err != nil {
				t.Fatalf("get updated config: %v", err)
			}
			cond := findAppliedCondition(got.Status.Conditions)
			if got.Status.Phase != vrouterv1.PhaseFailed || cond == nil || cond.Status != metav1.ConditionFalse ||
				cond.Reason != tc.wantReason {
				t.Fatalf("phase %q, Applied %+v; want Failed with reason %s", got.Status.Phase, cond, tc.wantReason)
			}
			if got.Status.Message != tc.wantMsg || cond.Message != tc.wantMsg {
				t.Errorf("message = %q\nwant      %q", got.Status.Message, tc.wantMsg)
			}
			if got.Status.ExecPID != 0 || got.Status.ObservedGeneration != 1 {
				t.Errorf("execPID %d, observedGeneration %d; want 0 and 1", got.Status.ExecPID, got.Status.ObservedGeneration)
			}
		})
	}
}
