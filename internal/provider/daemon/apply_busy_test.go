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

package daemon

import (
	"context"
	"testing"
	"time"

	controlpb "github.com/tjjh89017/vrouter-daemon/gen/go/controlpb"

	"github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// should keep exit code 75 of the daemon an ordinary exit code: the daemon
// runs no apply script and has no guest lock.
func TestGetExecStatus_ExitCode75IsNotApplyBusy(t *testing.T) {
	client := &fakeControlServiceClient{
		applyConfigFn: func(_ context.Context, _ *controlpb.ApplyConfigRequest) (*controlpb.ApplyConfigResponse, error) {
			return &controlpb.ApplyConfigResponse{ExitCode: types.ApplyBusyExitCode}, nil
		},
	}
	p := &Provider{client: client, agentID: "agent-1", timeoutSeconds: 60}
	pid, err := p.ExecScript(context.Background(), "set system host-name test", "", true)
	if err != nil {
		t.Fatalf("ExecScript: %v", err)
	}
	st, err := waitForExecDone(t, p, pid, 5*time.Second)
	if err != nil {
		t.Fatalf("GetExecStatus: %v", err)
	}
	if st.ExitCode != types.ApplyBusyExitCode || st.IsApplyBusy() {
		t.Fatalf("ExecStatus = %+v, want exit code 75 and not busy", st)
	}
}
