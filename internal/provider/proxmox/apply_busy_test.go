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

package proxmox

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// should report the busy exit code of the apply script as a busy router, and
// no other exit code.
func TestGetExecStatus_BusyExitCodeIsApplyBusy(t *testing.T) {
	for _, code := range []int{providertypes.ApplyBusyExitCode, 0, 1} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"exited":1,"exitcode":` + strconv.Itoa(code) + `}}`))
		}))
		p := &Provider{
			httpClient: &http.Client{Timeout: 5 * time.Second},
			endpoints:  []string{srv.URL}, tokenID: "id", tokenSecret: "secret",
			vmid: 100, cachedNode: "pve1",
		}
		st, err := p.GetExecStatus(t.Context(), 7)
		srv.Close()
		if err != nil {
			t.Fatalf("GetExecStatus: %v", err)
		}
		if got, want := st.IsApplyBusy(), code == providertypes.ApplyBusyExitCode; got != want {
			t.Fatalf("exit code %d: IsApplyBusy = %v, want %v", code, got, want)
		}
	}
}
