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
	"encoding/json"
	"net"
	"net/http"
	"sync"
	"testing"
)

// execSuccess is the status of a pod exec whose command exited with code 0.
const execSuccess = `{"metadata":{},"status":"Success"}`

// fakeQGA answers each virsh qemu-agent-command pod exec with the stdout that
// reply returns for the QGA command name, and records the commands in order.
type fakeQGA struct {
	reply func(execute string) string
	mu    sync.Mutex
	cmds  []string
	// argLen holds the length of the virsh argument of each command.
	argLen []int
}

func (f *fakeQGA) executed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cmds...)
}

// server returns a pod exec server that serves f.
func (f *fakeQGA) server(t *testing.T) string {
	t.Helper()
	ts := v5Server(t, func(r *http.Request, conn net.Conn) {
		command := r.URL.Query()["command"]
		var req struct {
			Execute string `json:"execute"`
		}
		arg := ""
		if len(command) > 0 {
			arg = command[len(command)-1]
			_ = json.Unmarshal([]byte(arg), &req)
		}
		f.mu.Lock()
		f.cmds = append(f.cmds, req.Execute)
		f.argLen = append(f.argLen, len(arg))
		f.mu.Unlock()
		writeExecResult(conn, f.reply(req.Execute), "", execSuccess)
	})
	return ts.URL
}
