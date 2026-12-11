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
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tjjh89017/vrouter-operator/internal/provider/qga"
	"github.com/tjjh89017/vrouter-operator/internal/provider/qga/guesttest"
)

// fakeGuestFS is a guest agent over a guesttest.Guest: guest-file-open,
// guest-file-write and guest-file-close write its files, and guest-exec and
// guest-exec-status run its commands.
type fakeGuestFS struct {
	guest   *guesttest.Guest
	mu      sync.Mutex
	handles map[int64]string
	opened  []string
	writes  int
	// calls holds the QGA command names in order; argLen and uriLen hold the
	// length of the virsh argument and of the request URI of each.
	calls  []string
	argLen []int
	uriLen []int
	// writeLen holds the decoded bytes of each guest-file-write.
	writeLen []int
	// failWrite and corruptWrite name a write, counted from 1, that fails or
	// whose first byte changes on the way.
	failWrite, corruptWrite int
	// shortWrite names a write that keeps one byte less than it was sent
	// and reports that count.
	shortWrite int
	// writeDelay holds the reply of each write after the data is written.
	writeDelay time.Duration
	// firstWriteHeld, when set, holds the first write until the second write
	// is done, and holds every start until both writes are done.
	firstWriteHeld bool
	secondWritten  chan struct{}
	failExec       bool
	// startReply, when set, is the reply to the start of the apply script,
	// which then does not run.
	startReply string
}

func newFakeGuestFS(t *testing.T) *fakeGuestFS {
	return &fakeGuestFS{
		guest:         guesttest.New(t),
		handles:       make(map[int64]string),
		secondWritten: make(chan struct{}),
	}
}

func (f *fakeGuestFS) wait(t *testing.T) {
	select {
	case <-f.secondWritten:
	case <-time.After(5 * time.Second):
		t.Error("the second write never came")
	}
}

func (f *fakeGuestFS) executed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeGuestFS) handle(t *testing.T, arg string, uriLen int) string {
	var req struct {
		Execute   string `json:"execute"`
		Arguments struct {
			Path   string   `json:"path"`
			Arg    []string `json:"arg"`
			Handle int64    `json:"handle"`
			Buf    string   `json:"buf-b64"`
			PID    int64    `json:"pid"`
		} `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(arg), &req); err != nil {
		t.Errorf("parse QGA command %q: %v", arg, err)
	}
	f.mu.Lock()
	f.calls = append(f.calls, req.Execute)
	f.argLen = append(f.argLen, len(arg))
	f.uriLen = append(f.uriLen, uriLen)
	f.mu.Unlock()
	a := req.Arguments
	switch req.Execute {
	case "guest-file-open":
		f.mu.Lock()
		defer f.mu.Unlock()
		h := int64(1000 + len(f.opened))
		f.opened = append(f.opened, a.Path)
		f.handles[h] = a.Path
		f.guest.Create(a.Path)
		return fmt.Sprintf(`{"return":%d}`, h)
	case "guest-file-write":
		data, _ := base64.StdEncoding.DecodeString(a.Buf)
		f.mu.Lock()
		f.writes++
		n := f.writes
		f.writeLen = append(f.writeLen, len(data))
		f.mu.Unlock()
		if n == f.failWrite {
			return `{"error":{"class":"GenericError","desc":"write failed"}}`
		}
		if n == f.corruptWrite {
			data[0]++
		}
		if n == f.shortWrite {
			data = data[:len(data)-1]
		}
		if f.firstWriteHeld && n == 1 {
			f.wait(t)
		}
		f.mu.Lock()
		p, open := f.handles[a.Handle]
		if open {
			f.guest.Append(p, data)
		}
		f.mu.Unlock()
		if !open {
			return `{"error":{"class":"GenericError","desc":"invalid handle"}}`
		}
		if f.firstWriteHeld && n == 2 {
			close(f.secondWritten)
		}
		time.Sleep(f.writeDelay)
		return fmt.Sprintf(`{"return":{"count":%d,"eof":false}}`, len(data))
	case "guest-file-close":
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.handles, a.Handle)
		return `{"return":{}}`
	case "guest-exec":
		if a.Path != "/bin/rm" {
			if f.failExec {
				return `{"error":{"class":"GenericError","desc":"exec failed"}}`
			}
			if f.startReply != "" {
				return f.startReply
			}
			if f.firstWriteHeld {
				f.wait(t)
			}
		}
		pid := f.guest.Exec(append([]string{a.Path}, a.Arg...))
		return fmt.Sprintf(`{"return":{"pid":%d}}`, pid)
	case "guest-exec-status":
		r, ok := f.guest.Result(a.PID)
		if !ok {
			return `{"error":{"class":"GenericError","desc":"Invalid parameter 'pid'"}}`
		}
		return fmt.Sprintf(`{"return":{"exited":true,"exitcode":%d,"err-data":%q}}`,
			r.ExitCode, base64.StdEncoding.EncodeToString([]byte(r.Stderr)))
	}
	t.Errorf("unexpected QGA command %q", arg)
	return `{"return":{}}`
}

func (f *fakeGuestFS) server(t *testing.T) string {
	t.Helper()
	ts := v5Server(t, func(r *http.Request, conn net.Conn) {
		command := r.URL.Query()["command"]
		arg := ""
		if len(command) > 0 {
			arg = command[len(command)-1]
		}
		writeExecResult(conn, f.handle(t, arg, len(r.RequestURI)), "", execSuccess)
	})
	return ts.URL
}

// should make each start run the script that the same dispatch wrote, also
// when the writes of two dispatches interleave: the first write lands after
// the second one, and both starts come after both writes.
func TestExecScript_EachDispatchRunsItsOwnScript(t *testing.T) {
	f := newFakeGuestFS(t)
	f.firstWriteHeld = true
	host := f.server(t)

	configs := []string{"set system host-name config-a", "set system host-name config-b"}
	pids := make([]int64, len(configs))
	var wg sync.WaitGroup
	for i, config := range configs {
		// Each reconcile builds its own provider, so each dispatch has one.
		p := New(qgaClients(t, host), "vm1", "ns")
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
	if len(f.opened) != 2 || f.opened[0] == f.opened[1] {
		t.Errorf("part files = %q, want two different files", f.opened)
	}
}

// should remove the part file when the start fails, so the file and the
// configuration in it do not stay in the guest.
func TestExecScript_RemovesScriptWhenStartFails(t *testing.T) {
	f := newFakeGuestFS(t)
	f.failExec = true
	p := New(qgaClients(t, f.server(t)), "vm1", "ns")
	if _, err := p.ExecScript(t.Context(), "set system host-name r1", "", true); err == nil {
		t.Fatal("ExecScript returned nil error, want the start error")
	}
	if files := f.guest.Files(); len(files) != 0 {
		t.Errorf("files after the failed start: %q, want none", files)
	}
}

// should fail the dispatch and start nothing when the guest agent reports a
// write shorter than its chunk, and remove the part file.
func TestExecScript_ShortWriteStartsNothing(t *testing.T) {
	f := newFakeGuestFS(t)
	f.shortWrite = 2
	p := New(qgaClients(t, f.server(t)), "vm1", "ns")
	_, err := p.ExecScript(t.Context(), configForScript(t, qga.MaxScriptBytes), "", true)
	if err == nil || !strings.Contains(err.Error(), "guest-file-write 2 of") ||
		!strings.Contains(err.Error(), "the guest agent wrote") {
		t.Fatalf("ExecScript error = %v, want the short write of write 2", err)
	}
	for _, argv := range f.guest.Execs() {
		if argv[0] != "/bin/rm" {
			t.Errorf("guest command %q ran, want only the removal", argv[:2])
		}
	}
	if files := f.guest.Files(); len(files) != 0 {
		t.Errorf("files after the short write: %q, want none", files)
	}
}

// should end a transfer that passes its time bound or the deadline of the
// caller, so the reconcile worker is not held, and still close the handle
// and remove the part file after the transfer has ended.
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
			f.writeDelay = 50 * time.Millisecond
			clients := qgaClients(t, f.server(t))
			clients.WriteChunk = RemoteWriteChunk
			p := New(clients, "vm1", "ns")
			p.transferTimeout = tc.transferTimeout
			ctx, cancel := context.WithTimeout(t.Context(), tc.callerTimeout)
			defer cancel()
			// 65 writes of 50 ms each take more than 3 seconds without a bound.
			start := time.Now()
			_, err := p.ExecScript(ctx, configForScript(t, qga.MaxScriptBytes), "", true)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("ExecScript error = %v, want the deadline", err)
			}
			if took := time.Since(start); took > 2*time.Second {
				t.Errorf("ExecScript took %s, want it ended near the 300 ms bound", took)
			}
			if calls := f.executed(); !slices.Contains(calls, "guest-file-close") {
				t.Errorf("guest calls = %v, want the handle closed", calls)
			}
			for _, argv := range f.guest.Execs() {
				if argv[0] != "/bin/rm" {
					t.Errorf("guest command %q ran, want only the removal", argv[:2])
				}
			}
			if files := f.guest.Files(); len(files) != 0 {
				t.Errorf("files after the transfer ended: %q, want none", files)
			}
		})
	}
}

// should read the boot ID of a remote VM with the same one guest-exec and
// one guest-exec-status, outside the transfer: the remote write chunk and the
// transfer time bound do not apply to it.
func TestBootID_RemoteReadIsNoTransfer(t *testing.T) {
	f := bootIDGuest(bootIDOutput, 0)
	clients := qgaClients(t, f.server(t))
	clients.WriteChunk = RemoteWriteChunk
	p := New(clients, "vm1", "ns")
	p.transferTimeout = time.Nanosecond
	if _, _, err := p.BootID(t.Context()); err != nil {
		t.Fatalf("BootID: %v", err)
	}
	if got, want := f.executed(), []string{"guest-exec", "guest-exec-status"}; !slices.Equal(got, want) {
		t.Fatalf("QGA commands = %v, want %v", got, want)
	}
}
