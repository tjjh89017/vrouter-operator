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
	"strings"
	"testing"
)

// guest-exec replies that carry no usable process ID.
var badStartReplies = map[string]string{
	"no pid":       `{"return":{}}`,
	"zero pid":     `{"return":{"pid":0}}`,
	"negative pid": `{"return":{"pid":-4}}`,
}

// should refuse a start reply without a positive process ID instead of
// returning it as the handle of the apply, which no status poll can read.
func TestExecScript_RefusesNonPositivePID(t *testing.T) {
	for name, reply := range badStartReplies {
		t.Run(name, func(t *testing.T) {
			f := newFakeGuestFS(t)
			f.startReply = reply
			p := New(qgaClients(t, f.server(t)), "vm1", "ns")
			pid, err := p.ExecScript(t.Context(), "set system host-name r1", "", true)
			if err == nil || !strings.Contains(err.Error(), "process ID") {
				t.Fatalf("ExecScript = %d, %v; want an error about the process ID", pid, err)
			}
		})
	}
}

// should fail a probe command whose start reply has no positive process ID,
// instead of polling the status of that ID.
func TestRunGuestExecCapture_RefusesNonPositivePID(t *testing.T) {
	for name, reply := range badStartReplies {
		t.Run(name, func(t *testing.T) {
			f := &fakeQGA{reply: func(execute string) string {
				if execute == "guest-exec" {
					return reply
				}
				return `{"return":{"exited":true,"exitcode":0}}`
			}}
			p := New(qgaClients(t, f.server(t)), "vm1", "ns")
			out, err := p.runGuestExecCapture(t.Context(), `{"execute":"guest-exec"}`)
			if err == nil || !strings.Contains(err.Error(), "process ID") {
				t.Fatalf("runGuestExecCapture = %q, %v; want an error about the process ID", out, err)
			}
			if got := f.executed(); len(got) != 1 {
				t.Fatalf("QGA commands = %q, want only the start", got)
			}
		})
	}
}
