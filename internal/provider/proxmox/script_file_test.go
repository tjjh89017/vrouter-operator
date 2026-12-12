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
	// holdWrite names a file-write, counted from 1, whose reply waits after
	// its data is written until the removal command has run, so a deadline
	// passes while that part waits.
	holdWrite int
	// onHold, when set, runs when the held write starts to wait.
	onHold func()
	// lateWrite names a file-write, counted from 1, that waits after its
	// body is read and before its file is created until the removal command
	// has run: a write that reaches the guest after the cleanup.
	lateWrite int
	// onLate, when set, runs when the late write starts to wait.
	onLate func()
	// removed is closed when the first removal command has run; done is
	// closed when the test ends, so no held handler outlives it.
	removed, done chan struct{}
	removeOnce    sync.Once
	// writes counts the file-write handlers that have started and not
	// returned.
	writes sync.WaitGroup
	// beforeRemoval holds the files created before the first removal
	// command ran.
	beforeRemoval []string
	// holdFirstWrite holds the first write until the second write is done,
	// and holds every start until both writes are done.
	holdFirstWrite bool
	secondWritten  chan struct{}
	failExec       bool
}

func newFakeGuestFS(t *testing.T) *fakeGuestFS {
	f := &fakeGuestFS{guest: guesttest.New(t), secondWritten: make(chan struct{}),
		removed: make(chan struct{}), done: make(chan struct{})}
	t.Cleanup(func() { close(f.done) })
	return f
}

// untilRemoved waits until the first removal command has run or the test
// has ended.
func (f *fakeGuestFS) untilRemoved() {
	select {
	case <-f.removed:
	case <-f.done:
	}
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
		f.writes.Add(1)
		defer f.writes.Done()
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
		// Without encode, PVE encodes the content itself and the file gets
		// it as it is; with encode=0 the content is already base64.
		data := []byte(payload.Content)
		if payload.Encode != nil {
			if *payload.Encode != 0 {
				t.Errorf("file-write encode = %d, want 0 or none", *payload.Encode)
			}
			var err error
			if data, err = base64.StdEncoding.DecodeString(payload.Content); err != nil {
				t.Errorf("file-write content is not base64: %v", err)
			}
		}
		if n == f.corruptWrite {
			data[0]++
		}
		if f.holdFirstWrite && n == 1 {
			f.wait(t)
		}
		if n == f.lateWrite {
			if f.onLate != nil {
				f.onLate()
			}
			f.untilRemoved()
		}
		f.mu.Lock()
		select {
		case <-f.removed:
		default:
			f.beforeRemoval = append(f.beforeRemoval, payload.File)
		}
		f.guest.Create(payload.File)
		f.guest.Append(payload.File, data)
		f.mu.Unlock()
		if f.holdFirstWrite && n == 2 {
			close(f.secondWritten)
		}
		if n == f.holdWrite {
			if f.onHold != nil {
				f.onHold()
			}
			f.untilRemoved()
		}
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
		// The lock orders the removal against the creation of a file, so
		// beforeRemoval holds exactly the files that existed when it ran.
		f.mu.Lock()
		pid := f.guest.Exec(payload.Command)
		if payload.Command[0] == "/bin/rm" {
			f.removeOnce.Do(func() { close(f.removed) })
		}
		f.mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"data":{"pid":%d}}`, pid)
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
	script, err := qga.RenderScript("x", "", true)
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

// manualDeadline is a context whose deadline passes when the test calls
// pass, so the order of the deadline and the requests is fixed.
type manualDeadline struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func newManualDeadline(parent context.Context) *manualDeadline {
	return &manualDeadline{Context: parent, done: make(chan struct{})}
}

func (c *manualDeadline) Done() <-chan struct{} { return c.done }

func (c *manualDeadline) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func (c *manualDeadline) pass() { c.once.Do(func() { close(c.done) }) }

// should end a transfer whose part waits when the transfer bound or the
// caller's deadline passes, and remove every part file that the guest had
// when the cleanup ran. The reply of a written part waits until the removal
// has run, so the deadline passes while it waits: the caller's deadline
// passes when that part starts to wait, and the transfer bound of 1 s
// passes during the wait. A write that reaches the guest only after the
// removal can leave its file (see
// TestExecScript_WriteAfterCleanupLeavesItsPart); this test checks the files
// that existed when the removal ran, after every write handler returned.
func TestExecScript_TransferTimeoutEndsSlowTransfer(t *testing.T) {
	cases := map[string]struct {
		transferTimeout time.Duration
		holdWrite       int
		manual          bool
	}{
		// The first part is the one that waits: it is sent at once, so it
		// reaches the guest well within the bound.
		"transfer bound":  {transferTimeout: time.Second, holdWrite: 1},
		"caller deadline": {holdWrite: 2, manual: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeGuestFS(t)
			f.holdWrite = tc.holdWrite
			p, srv := newCachedNodeProvider(f.handler(t))
			defer srv.Close()
			p.transferTimeout = tc.transferTimeout
			ctx := t.Context()
			if tc.manual {
				deadline := newManualDeadline(t.Context())
				f.onHold = deadline.pass
				ctx = deadline
			}
			// Without a bound the transfer waits for the held reply until
			// the test ends.
			start := time.Now()
			_, err := p.ExecScript(ctx, configForScript(t, qga.MaxScriptBytes), "", true)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("ExecScript error = %v, want the deadline", err)
			}
			if took := time.Since(start); took > 10*time.Second {
				t.Errorf("ExecScript took %s, want it ended by the deadline", took)
			}
			f.writes.Wait()
			for _, argv := range f.guest.Execs() {
				if argv[0] != "/bin/rm" {
					t.Errorf("guest command %q ran, want only the removal", argv[:2])
				}
			}
			if f.execs.Load() != 1 {
				t.Errorf("agent/exec calls = %d, want only the removal", f.execs.Load())
			}
			f.mu.Lock()
			before := slices.Clone(f.beforeRemoval)
			f.mu.Unlock()
			if len(before) < tc.holdWrite {
				t.Errorf("files written before the removal: %q, want the first %d parts", before, tc.holdWrite)
			}
			for _, file := range f.guest.Files() {
				if slices.Contains(before, file) {
					t.Errorf("file %s existed when the removal ran and is still there", file)
				}
			}
		})
	}
}

// should show the limit of the cleanup: a part write that the caller's
// deadline ended on the client side, but that reaches the guest only after
// the removal command, creates its part file after the removal. The file
// stays in /root until the stale-file sweep of a later apply script removes
// part files older than StaleScriptMinutes.
func TestExecScript_WriteAfterCleanupLeavesItsPart(t *testing.T) {
	f := newFakeGuestFS(t)
	f.lateWrite = 2
	p, srv := newCachedNodeProvider(f.handler(t))
	defer srv.Close()
	// The caller's deadline passes when the second write has reached the
	// guest and waits, not after a fixed time: a deadline that passes before
	// the second write is sent leaves no late write to check. The second
	// write creates its file only after the removal has run.
	deadline := newManualDeadline(t.Context())
	f.onLate = deadline.pass
	_, err := p.ExecScript(deadline, configForScript(t, qga.MaxScriptBytes), "", true)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ExecScript error = %v, want the deadline", err)
	}
	f.writes.Wait()
	files := f.guest.Files()
	if len(files) != 1 || !strings.HasPrefix(files[0], "/root/vrouter-apply-") ||
		!strings.HasSuffix(files[0], ".0001"+qga.PartSuffix) {
		t.Fatalf("files after the late write: %q, want only the second part", files)
	}
}
