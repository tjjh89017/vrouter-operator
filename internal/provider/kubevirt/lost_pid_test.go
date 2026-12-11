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
	"errors"
	"testing"

	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// virshFailure is the status of a pod exec whose virsh exited with code 1.
const virshFailure = `{"metadata":{},"status":"Failure","reason":"NonZeroExitCode",` +
	`"details":{"causes":[{"reason":"ExitCode","message":"1"}]},"message":"command terminated with non-zero exit code"}`

// should report a guest-exec-status that the guest agent answers with its
// unknown-pid error as a lost result, in the form virsh prints it: libvirt
// turns the agent error into "unable to execute QEMU agent command '<cmd>':
// <desc>" and virsh writes it to stderr after the error class, which changed
// in libvirt 11.2, and exits 1. Every other failure
// stays a plain error.
func TestGetExecStatus_UnknownPIDIsLost(t *testing.T) {
	tests := []struct {
		name   string
		stderr string
		status string
		lost   bool
	}{
		{"QEMU before 8.2", "error: internal error: unable to execute QEMU agent command 'guest-exec-status': Invalid parameter 'pid'\n", virshFailure, true},
		{"libvirt 11.2 and later", "error: guest agent command failed: unable to execute QEMU agent command 'guest-exec-status': PID ld does not exist\n", virshFailure, true},
		{"carriage return at the line end", "error: internal error: unable to execute QEMU agent command 'guest-exec-status': Invalid parameter 'pid'\r\n", virshFailure, true},
		{"QEMU 8.2 and later", "error: internal error: unable to execute QEMU agent command 'guest-exec-status': PID ld does not exist\n", virshFailure, true},
		{"PID with its number", "error: internal error: unable to execute QEMU agent command 'guest-exec-status': PID 1234 does not exist\n", virshFailure, true},
		{"another parameter", "error: internal error: unable to execute QEMU agent command 'guest-exec-status': Invalid parameter 'handle'\n", virshFailure, false},
		{"another command", "error: internal error: unable to execute QEMU agent command 'guest-exec': Invalid parameter 'pid'\n", virshFailure, false},
		{"more after the text", "error: internal error: unable to execute QEMU agent command 'guest-exec-status': Invalid parameter 'pid' or something\n", virshFailure, false},
		{"more after the PID text", "error: internal error: unable to execute QEMU agent command 'guest-exec-status': PID ld does not exist yet\n", virshFailure, false},
		{"agent not responding", "error: Guest agent is not responding: QEMU guest agent is not connected\n", virshFailure, false},
		{"exec that succeeded", "unable to execute QEMU agent command 'guest-exec-status': Invalid parameter 'pid'\n", execSuccess, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := scriptedExecServer(t, "", tt.stderr, tt.status)
			p := New(qgaClients(t, ts.URL), "vm1", "ns")
			_, err := p.GetExecStatus(t.Context(), 42)
			if err == nil {
				t.Fatalf("GetExecStatus = nil error, want an error")
			}
			if got := errors.Is(err, providertypes.ErrExecResultLost); got != tt.lost {
				t.Fatalf("GetExecStatus = %v; lost = %v, want %v", err, got, tt.lost)
			}
		})
	}
}
