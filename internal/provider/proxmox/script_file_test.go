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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tjjh89017/vrouter-operator/internal/provider/qga"
	"github.com/tjjh89017/vrouter-operator/internal/provider/qga/guesttest"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// fakeGuestFS is a PVE agent API over a guesttest.Guest: agent/file-write
// writes its files with the content limit and the body limit of PVE, and
// agent/exec and agent/exec-status run its commands.
type fakeGuestFS struct {
	guest   *guesttest.Guest
	mu      sync.Mutex
	written []string
	// bodies and contents hold the body bytes and the content characters of
	// each file-write.
	bodies, contents []int
	execs            atomic.Int32
	// failWrite and corruptWrite name a file-write, counted from 1, that
	// fails or whose first byte changes on the way.
	failWrite, corruptWrite int
	// writeDelay holds the reply of each file-write after the data is
	// written.
	writeDelay time.Duration
	// holdFirstWrite holds the first write until the second write is done,
	// and holds every start until both writes are done.
	holdFirstWrite bool
	secondWritten  chan struct{}
	failExec       bool
}

func newFakeGuestFS(t *testing.T) *fakeGuestFS {
	return &fakeGuestFS{guest: guesttest.New(t), secondWritten: make(chan struct{})}
}

func (f *fakeGuestFS) wait(t *testing.T) {
	select {
	case <-f.secondWritten:
	case <-time.After(4 * time.Second):
		t.Error("the second write never came")
	}
}

func (f *fakeGuestFS) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(fmt.Sprintf("/api2/json/nodes/%s/qemu/%d/agent/file-write", testNode, testVMID), func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload struct {
			File    string `json:"file"`
			Content string `json:"content"`
			Encode  *int   `json:"encode"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Errorf("decode file-write payload: %v", err)
		}
		f.mu.Lock()
		f.written = append(f.written, payload.File)
		f.bodies = append(f.bodies, len(body))
		f.contents = append(f.contents, len([]rune(payload.Content)))
		n := len(f.written)
		f.mu.Unlock()
		if len(body) > maxPostBody || len([]rune(payload.Content)) > maxFileWriteContent {
			http.Error(w, "data too large", http.StatusBadRequest)
			return
		}
		if n == f.failWrite {
			http.Error(w, "write failed", http.StatusInternalServerError)
			return
		}
		if payload.Encode == nil || *payload.Encode != 0 {
			t.Errorf("file-write encode = %v, want 0 for base64 content", payload.Encode)
		}
		data, err := base64.StdEncoding.DecodeString(payload.Content)
		if err != nil {
			t.Errorf("file-write content is not base64: %v", err)
		}
		if n == f.corruptWrite {
			data[0]++
		}
		if f.holdFirstWrite && n == 1 {
			f.wait(t)
		}
		f.guest.Create(payload.File)
		f.guest.Append(payload.File, data)
		if f.holdFirstWrite && n == 2 {
			close(f.secondWritten)
		}
		time.Sleep(f.writeDelay)
		_, _ = w.Write([]byte(`{"data":null}`))
	})
	mux.HandleFunc(fmt.Sprintf("/api2/json/nodes/%s/qemu/%d/agent/exec", testNode, testVMID), func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Command []string `json:"command"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode exec payload: %v", err)
		}
		f.execs.Add(1)
		if payload.Command[0] != "/bin/rm" {
			if f.failExec {
				http.Error(w, "exec failed", http.StatusInternalServerError)
				return
			}
			if f.holdFirstWrite {
				f.wait(t)
			}
		}
		_, _ = fmt.Fprintf(w, `{"data":{"pid":%d}}`, f.guest.Exec(payload.Command))
	})
	mux.HandleFunc(fmt.Sprintf("/api2/json/nodes/%s/qemu/%d/agent/exec-status", testNode, testVMID), func(w http.ResponseWriter, r *http.Request) {
		var pid int64
		_, _ = fmt.Sscan(r.URL.Query().Get("pid"), &pid)
		res, ok := f.guest.Result(pid)
		if !ok {
			http.Error(w, "unknown pid", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(execStatusResponse(true, res.ExitCode, "", res.Stderr))
	})
	return mux
}

// configForScript returns a config that renders, with no commands and save
// on, to a script of exactly size bytes. The config compresses poorly, so a
// large one needs several parts.
func configForScript(t *testing.T, size int) string {
	t.Helper()
	n := size - scriptOverhead(t)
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

// scriptOverhead returns the size of a script rendered with an empty-ish
// config, minus that config, with no commands and save on.
func scriptOverhead(t *testing.T) int {
	t.Helper()
	script, err := qga.RenderScript("x", "", true)
	if err != nil {
		t.Fatalf("RenderScript: %v", err)
	}
	return len(script) - 1
}

// should make each start run the script that the same dispatch wrote, also
// when the writes of two dispatches interleave: the first write lands after
// the second one, and both starts come after both writes.
func TestExecScript_EachDispatchRunsItsOwnScript(t *testing.T) {
	f := newFakeGuestFS(t)
	f.holdFirstWrite = true
	handler := f.handler(t)

	configs := []string{"set system host-name config-a", "set system host-name config-b"}
	pids := make([]int64, len(configs))
	var wg sync.WaitGroup
	for i, config := range configs {
		// Each reconcile builds its own provider, so each dispatch has one.
		p, srv := newCachedNodeProvider(handler)
		defer srv.Close()
		wg.Go(func() {
			pid, err := p.ExecScript(t.Context(), config, "", true)
			if err != nil {
				t.Errorf("ExecScript(%q): %v", config, err)
			}
			pids[i] = pid
		})
	}
	wg.Wait()

	ran := f.guest.Ran()
	for i, config := range configs {
		if !strings.Contains(string(ran[pids[i]]), config+"\n") {
			t.Errorf("dispatch of %q ran a script without its config:\n%s", config, ran[pids[i]])
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.written) != 2 || f.written[0] == f.written[1] {
		t.Errorf("part files = %q, want two different files", f.written)
	}
}

// should remove the part file when the start fails, so the file and the
// configuration in it do not stay in the guest.
func TestExecScript_RemovesScriptWhenStartFails(t *testing.T) {
	f := newFakeGuestFS(t)
	f.failExec = true
	p, srv := newCachedNodeProvider(f.handler(t))
	defer srv.Close()
	if _, err := p.ExecScript(t.Context(), "set system host-name r1", "", true); err == nil {
		t.Fatal("ExecScript returned nil error, want the start error")
	}
	if files := f.guest.Files(); len(files) != 0 {
		t.Errorf("files after the failed start: %q, want none", files)
	}
}

// should write a script larger than one part in full parts, each within the
// content limit and the 64 KiB body limit of PVE, start it once and leave no
// part file behind.
func TestExecScript_LargeScriptArrivesWholeAndRuns(t *testing.T) {
	f := newFakeGuestFS(t)
	p, srv := newCachedNodeProvider(f.handler(t))
	defer srv.Close()
	config := configForScript(t, qga.MaxScriptBytes)
	pid, err := p.ExecScript(t.Context(), config, "", true)
	if err != nil {
		t.Fatalf("ExecScript: %v", err)
	}
	f.mu.Lock()
	contents, bodies := slices.Clone(f.contents), slices.Clone(f.bodies)
	f.mu.Unlock()
	if len(contents) < 3 || f.execs.Load() != 1 {
		t.Fatalf("%d file-writes and %d execs, want several writes and one start", len(contents), f.execs.Load())
	}
	for i, n := range contents {
		if (i < len(contents)-1 && n != maxFileWriteContent) || n > maxFileWriteContent || bodies[i] > maxPostBody {
			t.Fatalf("file-write %d carries %d characters in %d body bytes, want full parts of %d within %d",
				i+1, n, bodies[i], maxFileWriteContent, maxPostBody)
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

// should remove every part written so far, and start nothing, when a part
// in the middle fails.
func TestExecScript_FailedMiddlePartLeavesNothing(t *testing.T) {
	f := newFakeGuestFS(t)
	f.failWrite = 2
	p, srv := newCachedNodeProvider(f.handler(t))
	defer srv.Close()
	if _, err := p.ExecScript(t.Context(), configForScript(t, qga.MaxScriptBytes), "", true); err == nil {
		t.Fatal("ExecScript returned nil error, want the write error")
	}
	if n := len(f.written); n != 2 {
		t.Errorf("file-writes = %d, want 2: none after the failed one", n)
	}
	for _, argv := range f.guest.Execs() {
		if argv[0] != "/bin/rm" {
			t.Errorf("guest command %q ran, want only the removal", argv[:2])
		}
	}
	if files := f.guest.Files(); len(files) != 0 {
		t.Errorf("files after the failed part: %q, want none", files)
	}
}

// should run nothing and leave no file when a part changes on the way.
func TestExecScript_CorruptPartRunsNothing(t *testing.T) {
	f := newFakeGuestFS(t)
	f.corruptWrite = 2
	p, srv := newCachedNodeProvider(f.handler(t))
	defer srv.Close()
	pid, err := p.ExecScript(t.Context(), configForScript(t, qga.MaxScriptBytes), "", true)
	if err != nil {
		t.Fatalf("ExecScript: %v", err)
	}
	st, err := p.GetExecStatus(t.Context(), pid)
	if err != nil {
		t.Fatalf("GetExecStatus: %v", err)
	}
	if st.ExitCode != qga.ScriptMismatchExitCode || !strings.Contains(st.Stderr, qga.ScriptMismatchMessage) {
		t.Fatalf("status = %+v, want exit %d with the mismatch message", st, qga.ScriptMismatchExitCode)
	}
	if ran := f.guest.Ran(); len(ran) != 0 {
		t.Errorf("scripts ran: %d, want none", len(ran))
	}
	if files := f.guest.Files(); len(files) != 0 {
		t.Errorf("files after the mismatch: %q, want none", files)
	}
}

// should keep the two API calls of a small script: one file-write and the
// start.
func TestExecScript_SmallScriptUsesOneWrite(t *testing.T) {
	f := newFakeGuestFS(t)
	p, srv := newCachedNodeProvider(f.handler(t))
	defer srv.Close()
	pid, err := p.ExecScript(t.Context(), "set system host-name r1", "run show version", true)
	if err != nil {
		t.Fatalf("ExecScript: %v", err)
	}
	if len(f.written) != 1 || f.execs.Load() != 1 {
		t.Fatalf("%d file-writes and %d execs, want 1 and 1", len(f.written), f.execs.Load())
	}
	ran := string(f.guest.Ran()[pid])
	if !strings.Contains(ran, "set system host-name r1\n") || !strings.Contains(ran, "run show version\n") {
		t.Fatalf("the start ran %q, want the script with config and commands", ran)
	}
}

// should refuse a script one byte above the limit with ErrScriptTooLarge
// and no API call; a script at the limit runs (see the large script test).
func TestExecScript_TooLargeMakesNoCall(t *testing.T) {
	var calls atomic.Int32
	p, srv := newCachedNodeProvider(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"data":{"pid":5}}`))
	}))
	defer srv.Close()
	_, err := p.ExecScript(t.Context(), configForScript(t, qga.MaxScriptBytes+1), "", true)
	var tooLarge *providertypes.ScriptTooLargeError
	if !errors.Is(err, providertypes.ErrScriptTooLarge) || !errors.As(err, &tooLarge) {
		t.Fatalf("ExecScript error = %v, want ErrScriptTooLarge", err)
	}
	if tooLarge.Provider != "Proxmox" || tooLarge.Size != qga.MaxScriptBytes+1 || tooLarge.Limit != qga.MaxScriptBytes {
		t.Errorf("error = %+v, want provider Proxmox, size %d, limit %d", tooLarge, qga.MaxScriptBytes+1, qga.MaxScriptBytes)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("API calls = %d, want none", n)
	}
}

// should end a transfer that passes its time bound or the deadline of the
// caller, so the reconcile worker is not held, and still remove the parts
// written so far after the transfer has ended.
func TestExecScript_TransferTimeoutEndsSlowTransfer(t *testing.T) {
	cases := map[string]struct {
		transferTimeout, callerTimeout time.Duration
	}{
		"transfer bound":  {transferTimeout: 300 * time.Millisecond, callerTimeout: time.Minute},
		"caller deadline": {callerTimeout: 300 * time.Millisecond},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeGuestFS(t)
			f.writeDelay = 200 * time.Millisecond
			p, srv := newCachedNodeProvider(f.handler(t))
			defer srv.Close()
			p.transferTimeout = tc.transferTimeout
			ctx, cancel := context.WithTimeout(t.Context(), tc.callerTimeout)
			defer cancel()
			// Six parts of 200 ms each take more than a second without a bound.
			start := time.Now()
			_, err := p.ExecScript(ctx, configForScript(t, qga.MaxScriptBytes), "", true)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("ExecScript error = %v, want the deadline", err)
			}
			if took := time.Since(start); took > 900*time.Millisecond {
				t.Errorf("ExecScript took %s, want it ended near the 300 ms bound", took)
			}
			for _, argv := range f.guest.Execs() {
				if argv[0] != "/bin/rm" {
					t.Errorf("guest command %q ran, want only the removal", argv[:2])
				}
			}
			if f.execs.Load() != 1 {
				t.Errorf("agent/exec calls = %d, want only the removal", f.execs.Load())
			}
			if files := f.guest.Files(); len(files) != 0 {
				t.Errorf("files after the transfer ended: %q, want none", files)
			}
		})
	}
}
