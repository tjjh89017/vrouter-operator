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
	"errors"
	"fmt"
	"net/http"
	"testing"

	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// rawAnswer writes an HTTP answer with its own status line, as PVE writes
// the message of a failed API call as the reason phrase.
func rawAnswer(t *testing.T, w http.ResponseWriter, statusLine, body string) {
	t.Helper()
	conn, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		t.Errorf("hijack: %v", err)
		return
	}
	defer func() { _ = conn.Close() }()
	_, _ = fmt.Fprintf(buf, "%s\r\nContent-Type: application/json;charset=UTF-8\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		statusLine, len(body), body)
	_ = buf.Flush()
}

// should report an agent/exec-status that PVE answers with the unknown-pid
// error of the guest agent as a lost result. PVE (qemu-server
// PVE/QemuServer/Agent.pm, check_agent_error) dies with "Agent error:
// <desc>", which the API server puts into the reason phrase of the 500
// status line, and newer pve-http-server releases also into the "message"
// field of the body. Every other error stays a plain error.
func TestGetExecStatus_UnknownPIDIsLost(t *testing.T) {
	tests := []struct {
		name       string
		statusLine string
		body       string
		lost       bool
	}{
		{"reason phrase, QEMU before 8.2", "HTTP/1.1 500 Agent error: Invalid parameter 'pid'", `{"data":null}`, true},
		{"reason phrase, QEMU 8.2 and later", "HTTP/1.1 500 Agent error: PID ld does not exist", `{"data":null}`, true},
		{"message field", "HTTP/1.1 500 Internal Server Error", `{"data":null,"message":"Agent error: Invalid parameter 'pid'\n"}`, true},
		{"another parameter", "HTTP/1.1 500 Agent error: Invalid parameter 'handle'", `{"data":null}`, false},
		{"without the agent prefix", "HTTP/1.1 500 Invalid parameter 'pid'", `{"data":null}`, false},
		{"agent not running", "HTTP/1.1 500 QEMU guest agent is not running", `{"data":null,"message":"QEMU guest agent is not running\n"}`, false},
		{"text only in the body", "HTTP/1.1 502 Bad Gateway", `<html>Agent error: Invalid parameter 'pid'</html>`, false},
		{"not a server error", "HTTP/1.1 400 Agent error: Invalid parameter 'pid'", `{"data":null}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc(fmt.Sprintf("/api2/json/nodes/%s/qemu/%d/agent/exec-status", testNode, testVMID),
				func(w http.ResponseWriter, r *http.Request) { rawAnswer(t, w, tt.statusLine, tt.body) })
			p, srv := newCachedNodeProvider(mux)
			defer srv.Close()
			_, err := p.GetExecStatus(context.Background(), 42)
			if err == nil {
				t.Fatalf("GetExecStatus = nil error, want an error")
			}
			if got := errors.Is(err, providertypes.ErrExecResultLost); got != tt.lost {
				t.Fatalf("GetExecStatus = %v; lost = %v, want %v", err, got, tt.lost)
			}
		})
	}
}
