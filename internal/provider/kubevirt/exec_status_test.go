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
	"strconv"
	"strings"
	"testing"
)

// guest-exec-status reply of a process that SIGKILL ended: QGA sets signal and
// leaves out exitcode.
const statusKilled = `{"return":{"exited":true,"signal":9,"out-data":"ZXhpdGVkCg=="}}`

// should not read a guest-exec-status reply without exitcode as exit code 0.
func TestGetExecStatus_SignalIsNotSuccess(t *testing.T) {
	f := &fakeQGA{reply: func(string) string { return statusKilled }}
	p := New(qgaClients(t, f.server(t)), "vm1", "ns")
	st, err := p.GetExecStatus(t.Context(), 7)
	if err != nil {
		t.Fatalf("GetExecStatus: %v", err)
	}
	if !st.Exited || st.Signal != 9 || st.ExitCode == 0 || st.Succeeded() {
		t.Fatalf("ExecStatus = %+v, want exited, signal 9, a non-zero exit code and no success", st)
	}
}

// should keep the exit code of a normal exit and report no signal.
func TestGetExecStatus_NormalExit(t *testing.T) {
	for _, code := range []int{0, 3} {
		reply := `{"return":{"exited":true,"exitcode":` + strconv.Itoa(code) + `}}`
		f := &fakeQGA{reply: func(string) string { return reply }}
		p := New(qgaClients(t, f.server(t)), "vm1", "ns")
		st, err := p.GetExecStatus(t.Context(), 7)
		if err != nil {
			t.Fatalf("GetExecStatus: %v", err)
		}
		if st.ExitCode != code || st.Signal != 0 || st.Succeeded() != (code == 0) {
			t.Fatalf("ExecStatus = %+v, want exit code %d and no signal", st, code)
		}
	}
}

// should fail a readiness probe command that a signal ended, even when its
// partial output looks ready.
func TestRunGuestExecCapture_SignalIsAnError(t *testing.T) {
	f := &fakeQGA{reply: func(execute string) string {
		if execute == "guest-exec" {
			return `{"return":{"pid":7}}`
		}
		return statusKilled
	}}
	p := New(qgaClients(t, f.server(t)), "vm1", "ns")
	out, err := p.runGuestExecCapture(t.Context(), `{"execute":"guest-exec"}`)
	if err == nil || !strings.Contains(err.Error(), "signal 9") {
		t.Fatalf("runGuestExecCapture = %q, %v; want an error that names signal 9", out, err)
	}
}
