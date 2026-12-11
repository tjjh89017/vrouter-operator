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
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// should refuse an agent/exec answer without a positive process ID instead
// of returning it as the handle of the apply, which no status poll can read.
func TestAgentExec_RefusesNonPositivePID(t *testing.T) {
	for name, answer := range map[string]string{
		"no pid":       `{"data":{}}`,
		"zero pid":     `{"data":{"pid":0}}`,
		"negative pid": `{"data":{"pid":-4}}`,
	} {
		t.Run(name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc(fmt.Sprintf("/api2/json/nodes/%s/qemu/%d/agent/file-write", testNode, testVMID),
				func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{"data":null}`)) })
			mux.HandleFunc(fmt.Sprintf("/api2/json/nodes/%s/qemu/%d/agent/exec", testNode, testVMID),
				func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(answer)) })
			p, srv := newCachedNodeProvider(mux)
			defer srv.Close()
			pid, err := p.ExecScript(context.Background(), "set system host-name r1", "", true)
			if err == nil || !strings.Contains(err.Error(), "process ID") {
				t.Fatalf("ExecScript = %d, %v; want an error about the process ID", pid, err)
			}
		})
	}
}
