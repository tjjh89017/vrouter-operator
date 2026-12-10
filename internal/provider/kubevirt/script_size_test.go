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
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/tjjh89017/vrouter-operator/internal/provider/qga"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// configForScript returns a config that renders, with no commands and save
// on, to a script of exactly size bytes. The config compresses poorly, so a
// large one needs several writes.
func configForScript(t *testing.T, size int) string {
	t.Helper()
	script, err := qga.RenderTransferScript("x", "", true)
	if err != nil {
		t.Fatalf("RenderScript: %v", err)
	}
	n := size - (len(script) - 1)
	b := make([]byte, 0, n)
	for x := uint32(7); len(b) < n; {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		if x%61 == 0 {
			b = append(b, '\n')
		} else {
			b = append(b, byte('a'+x%26))
		}
	}
	return string(b)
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

// writeCalls returns the guest-file-write calls of f, and checks the order
// of a whole transfer: open, the writes, close, then the start.
func writeCalls(t *testing.T, f *fakeGuestFS) []int {
	t.Helper()
	calls := f.executed()
	n := len(calls) - 3
	want := append(append([]string{"guest-file-open"}, slices.Repeat([]string{"guest-file-write"}, n)...),
		"guest-file-close", "guest-exec")
	if n < 1 || !slices.Equal(calls, want) {
		t.Fatalf("guest calls = %v, want open, writes, close, exec", calls)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.writeLen)
}

// checkChunks checks that every write but the last carries exactly chunk
// bytes and the last at most chunk bytes.
func checkChunks(t *testing.T, writes []int, chunk int) {
	t.Helper()
	for i, n := range writes {
		if (i < len(writes)-1 && n != chunk) || n > chunk || n == 0 {
			t.Fatalf("write %d of %d carries %d bytes, want chunks of %d: %v", i+1, len(writes), n, chunk, writes)
		}
	}
}

// should derive the local chunk from Linux MAX_ARG_STRLEN: the
// guest-file-write argument of a full chunk fits in 131071 bytes with the
// longest handle, and one more base64 group does not.
func TestMaxWriteChunk_FitsOneArgument(t *testing.T) {
	arg := func(n int) int {
		return len(guestFileWriteArg(-9223372036854775808, make([]byte, n)))
	}
	if got := arg(maxWriteChunk); got > 131071 {
		t.Fatalf("argument of a full chunk is %d bytes, want at most 131071", got)
	}
	if got := arg(maxWriteChunk + 3); got <= 131071 {
		t.Fatalf("argument of a chunk one base64 group larger is %d bytes, want more than 131071", got)
	}
}

// should write a script larger than one chunk in full chunks on one handle,
// each within the argument limit, and run the whole script.
func TestExecScript_LargeScriptArrivesWholeAndRuns(t *testing.T) {
	f := newFakeGuestFS(t)
	p := New(qgaClients(t, f.server(t)), "vm1", "ns")
	config := configForScript(t, qga.MaxScriptBytes)
	pid, err := p.ExecScript(t.Context(), config, "", true)
	if err != nil {
		t.Fatalf("ExecScript: %v", err)
	}
	writes := writeCalls(t, f)
	if len(writes) < 2 {
		t.Fatalf("%d writes, want a script that needs several", len(writes))
	}
	checkChunks(t, writes, maxWriteChunk)
	for i, n := range f.argLen {
		if n > maxArgStrlen {
			t.Errorf("argument of call %d is %d bytes, want at most %d", i, n, maxArgStrlen)
		}
	}
	ran := f.guest.Ran()[pid]
	if len(ran) != qga.MaxScriptBytes || !strings.Contains(string(ran), "\n"+config+"\n") {
		t.Fatalf("the start ran %d bytes, want the whole script of %d bytes", len(ran), qga.MaxScriptBytes)
	}
	if files := f.guest.Files(); len(files) != 0 {
		t.Errorf("files after the run: %q, want none", files)
	}
}

// should write in RemoteWriteChunk pieces for a remote cluster, so that the
// exec request URI of each write stays below the 8 KiB request line of a
// common reverse proxy.
func TestExecScript_RemoteChunksFitSmallRequestLine(t *testing.T) {
	f := newFakeGuestFS(t)
	clients := qgaClients(t, f.server(t))
	clients.WriteChunk = RemoteWriteChunk
	p := New(clients, "vm1", "ns")
	config := configForScript(t, 40_000)
	pid, err := p.ExecScript(t.Context(), config, "", true)
	if err != nil {
		t.Fatalf("ExecScript: %v", err)
	}
	writes := writeCalls(t, f)
	if len(writes) < 3 {
		t.Fatalf("%d writes, want a script that needs several", len(writes))
	}
	checkChunks(t, writes, RemoteWriteChunk)
	for i, n := range f.uriLen {
		if n > 7<<10 {
			t.Errorf("request URI of call %d (%s) is %d bytes, want at most 7 KiB", i, f.calls[i], n)
		}
	}
	if ran := f.guest.Ran()[pid]; !strings.Contains(string(ran), "\n"+config+"\n") {
		t.Fatalf("the start ran %d bytes without the config", len(ran))
	}
}

// should close the handle, remove the part file and start nothing when a
// write in the middle fails.
func TestExecScript_FailedMiddleWriteLeavesNothing(t *testing.T) {
	f := newFakeGuestFS(t)
	f.failWrite = 2
	p := New(qgaClients(t, f.server(t)), "vm1", "ns")
	_, err := p.ExecScript(t.Context(), configForScript(t, qga.MaxScriptBytes), "", true)
	if err == nil || !strings.Contains(err.Error(), "guest-file-write") {
		t.Fatalf("ExecScript error = %v, want the write error", err)
	}
	want := []string{"guest-file-open", "guest-file-write", "guest-file-write", "guest-file-close", "guest-exec"}
	if got := f.executed(); !slices.Equal(got, want) {
		t.Fatalf("guest calls = %v, want %v", got, want)
	}
	for _, argv := range f.guest.Execs() {
		if argv[0] != "/bin/rm" {
			t.Errorf("guest command %q ran, want only the removal", argv[:2])
		}
	}
	if files := f.guest.Files(); len(files) != 0 {
		t.Errorf("files after the failed write: %q, want none", files)
	}
}

// should run nothing and leave no file when a chunk changes on the way: the
// start finds that the sha256 does not match, and the status tells why.
func TestExecScript_CorruptChunkRunsNothing(t *testing.T) {
	f := newFakeGuestFS(t)
	f.corruptWrite = 2
	p := New(qgaClients(t, f.server(t)), "vm1", "ns")
	pid, err := p.ExecScript(t.Context(), configForScript(t, qga.MaxScriptBytes), "", true)
	if err != nil {
		t.Fatalf("ExecScript: %v", err)
	}
	st, err := p.GetExecStatus(t.Context(), pid)
	if err != nil {
		t.Fatalf("GetExecStatus: %v", err)
	}
	if _, ok := st.TransferFailure(); !ok {
		t.Fatalf("status = %+v, want exit %d with a transfer marker", st, providertypes.TransferFailedExitCode)
	}
	if ran := f.guest.Ran(); len(ran) != 0 {
		t.Errorf("scripts ran: %d, want none", len(ran))
	}
	if files := f.guest.Files(); len(files) != 0 {
		t.Errorf("files after the mismatch: %q, want none", files)
	}
}

// should keep the guest calls of a small script: open, one write, close and
// the start.
func TestExecScript_SmallScriptUsesOneWrite(t *testing.T) {
	f := newFakeGuestFS(t)
	p := New(qgaClients(t, f.server(t)), "vm1", "ns")
	pid, err := p.ExecScript(t.Context(), "set system host-name r1", "", true)
	if err != nil {
		t.Fatalf("ExecScript: %v", err)
	}
	if writes := writeCalls(t, f); len(writes) != 1 {
		t.Fatalf("%d writes, want 1", len(writes))
	}
	// Four pod execs, as before transfers in parts existed.
	want := []string{"guest-file-open", "guest-file-write", "guest-file-close", "guest-exec"}
	if calls := f.executed(); !slices.Equal(calls, want) {
		t.Fatalf("guest calls = %v, want %v", calls, want)
	}
	ran := string(f.guest.Ran()[pid])
	if !strings.Contains(ran, "set system host-name r1\n") {
		t.Fatalf("the start ran %q, want the script with the config", ran)
	}
	// The script came as a transfer in parts, so its sweep removes stale
	// part files as well.
	if !strings.Contains(ran, "-o -path '/root/vrouter-apply-*.part'") {
		t.Errorf("the script does not sweep part files:\n%s", ran)
	}
}

// should refuse a script above the limit with ErrScriptTooLarge before any
// guest call.
func TestExecScript_TooLargeMakesNoGuestCall(t *testing.T) {
	f := &fakeQGA{reply: applyReplies}
	p := New(qgaClients(t, f.server(t)), "vm1", "ns")
	_, err := p.ExecScript(t.Context(), configForScript(t, qga.MaxScriptBytes+1), "", true)
	var tooLarge *providertypes.ScriptTooLargeError
	if !errors.Is(err, providertypes.ErrScriptTooLarge) || !errors.As(err, &tooLarge) {
		t.Fatalf("ExecScript error = %v, want ErrScriptTooLarge", err)
	}
	if tooLarge.Size != qga.MaxScriptBytes+1 || tooLarge.Limit != qga.MaxScriptBytes || tooLarge.Provider != "KubeVirt" {
		t.Errorf("error = %+v, want size %d, limit %d, provider KubeVirt", tooLarge, qga.MaxScriptBytes+1, qga.MaxScriptBytes)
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

// should keep the request line of a remote write below 7 KiB with the
// longest names that Kubernetes allows: a namespace and a VM name of 63
// characters and a pod name of 253, and compressed data that the query
// escapes as it would escape random bytes.
func TestRemoteWriteChunk_RequestLineWithLongestNames(t *testing.T) {
	p := New(qgaClients(t, "https://api.example.com:6443"), strings.Repeat("v", 63), strings.Repeat("n", 63))
	data := []byte(configForScript(t, 200_000))
	tr, err := qga.NewTransfer("KubeVirt", data)
	if err != nil {
		t.Fatal(err)
	}
	domain := p.namespace + "_" + p.vmName
	for i, chunk := range tr.Chunks(RemoteWriteChunk) {
		u := p.execURL(p.namespace, strings.Repeat("p", 253), []string{"virsh", "qemu-agent-command", domain,
			guestFileWriteArg(math.MinInt64, chunk)})
		line := len("GET ") + len(u) + len(" HTTP/1.1\r\n")
		if line > 7<<10 {
			t.Fatalf("request line of write %d is %d bytes, want at most 7 KiB", i+1, line)
		}
	}
}

// should make no further guest call when guest-file-open fails: no file
// exists to remove, and a guest agent that does not answer would make each
// further call wait for its timeout.
func TestExecScript_FailedOpenMakesNoFurtherCall(t *testing.T) {
	f := &fakeQGA{reply: func(execute string) string {
		if execute == "guest-file-open" {
			return `{"error":{"class":"GenericError","desc":"open failed"}}`
		}
		return applyReplies(execute)
	}}
	p := New(qgaClients(t, f.server(t)), "vm1", "ns")
	if _, err := p.ExecScript(t.Context(), "set system host-name r1", "", true); err == nil {
		t.Fatal("ExecScript returned nil error, want the open error")
	}
	if got := f.executed(); !slices.Equal(got, []string{"guest-file-open"}) {
		t.Fatalf("guest calls = %v, want only guest-file-open", got)
	}
}
