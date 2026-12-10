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
	"slices"
	"strings"
	"testing"

	"github.com/tjjh89017/vrouter-operator/internal/provider/qga"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// configForScript returns a config that renders, with no commands and save
// on, to a script of exactly size bytes.
func configForScript(t *testing.T, size int) string {
	t.Helper()
	script, err := qga.RenderScript("x", "", true)
	if err != nil {
		t.Fatalf("RenderScript: %v", err)
	}
	return strings.Repeat("x", size-(len(script)-1))
}

// applyReplies answers the QGA commands of one ExecScript call.
func applyReplies(execute string) string {
	switch execute {
	case "guest-file-open":
		return `{"return":1000}`
	case "guest-file-write":
		return `{"return":{"count":1,"eof":false}}`
	case "guest-exec":
		return `{"return":{"pid":5}}`
	}
	return `{"return":{}}`
}

// should derive the script limit from Linux MAX_ARG_STRLEN: the
// guest-file-write argument of a script at the limit fits in 131071 bytes
// with the longest handle, and one more base64 group does not.
func TestMaxScriptBytes_FitsOneArgument(t *testing.T) {
	arg := func(n int) int {
		return len(guestFileWriteArg(-9223372036854775808, make([]byte, n)))
	}
	if got := arg(maxScriptBytes); got > 131071 {
		t.Fatalf("argument at the limit is %d bytes, want at most 131071", got)
	}
	if got := arg(maxScriptBytes + 1); got <= 131071 {
		t.Fatalf("argument one byte above the limit is %d bytes, want more than 131071", got)
	}
}

// should dispatch a script exactly at the limit.
func TestExecScript_AtLimitIsDispatched(t *testing.T) {
	f := &fakeQGA{reply: applyReplies}
	p := New(qgaClients(t, f.server(t)), "vm1", "ns")
	pid, err := p.ExecScript(t.Context(), configForScript(t, maxScriptBytes), "", true)
	if err != nil || pid != 5 {
		t.Fatalf("ExecScript = %d, %v; want pid 5", pid, err)
	}
	for i, n := range f.argLen {
		if n > 131071 {
			t.Errorf("argument of %s is %d bytes, want at most 131071", f.executed()[i], n)
		}
	}
}

// should refuse a script above the limit with ErrScriptTooLarge before any
// guest call, so the old script on the guest stays and no handle opens.
func TestExecScript_TooLargeMakesNoGuestCall(t *testing.T) {
	f := &fakeQGA{reply: applyReplies}
	p := New(qgaClients(t, f.server(t)), "vm1", "ns")
	_, err := p.ExecScript(t.Context(), configForScript(t, maxScriptBytes+1), "", true)
	var tooLarge *providertypes.ScriptTooLargeError
	if !errors.Is(err, providertypes.ErrScriptTooLarge) || !errors.As(err, &tooLarge) {
		t.Fatalf("ExecScript error = %v, want ErrScriptTooLarge", err)
	}
	if tooLarge.Size != maxScriptBytes+1 || tooLarge.Limit != maxScriptBytes || tooLarge.Provider != "KubeVirt" {
		t.Errorf("error = %+v, want size %d, limit %d, provider KubeVirt", tooLarge, maxScriptBytes+1, maxScriptBytes)
	}
	if cmds := f.executed(); len(cmds) != 0 {
		t.Errorf("guest calls = %v, want none", cmds)
	}
}

// should close the guest file handle and remove the file when the write
// fails, so a failed apply leaks neither a QGA handle nor a script file.
func TestExecScript_ClosesHandleWhenWriteFails(t *testing.T) {
	f := &fakeQGA{reply: func(execute string) string {
		if execute == "guest-file-write" {
			return `{"error":{"class":"GenericError","desc":"write failed"}}`
		}
		return applyReplies(execute)
	}}
	p := New(qgaClients(t, f.server(t)), "vm1", "ns")
	if _, err := p.ExecScript(t.Context(), "set system host-name r1", "", true); err == nil {
		t.Fatal("ExecScript returned nil error, want the write error")
	}
	want := []string{"guest-file-open", "guest-file-write", "guest-file-close", "guest-exec"}
	if got := f.executed(); !slices.Equal(got, want) {
		t.Fatalf("guest calls = %v, want %v", got, want)
	}
}
