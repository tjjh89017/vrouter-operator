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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGuestFS is a guest agent with a file system: it records the files that
// guest-file-open/write create and the script that each guest-exec of
// /bin/vbash runs.
type fakeGuestFS struct {
	mu      sync.Mutex
	files   map[string]string
	handles map[int64]string
	opened  []string
	ran     map[int64]string
	writes  int
	// firstWriteHeld, when set, holds the first write until the second write
	// is done, and holds every guest-exec until both writes are done.
	firstWriteHeld bool
	secondWritten  chan struct{}
	failExec       bool
}

func newFakeGuestFS() *fakeGuestFS {
	return &fakeGuestFS{
		files:         make(map[string]string),
		handles:       make(map[int64]string),
		ran:           make(map[int64]string),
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

func (f *fakeGuestFS) handle(t *testing.T, arg string) string {
	var req struct {
		Execute   string `json:"execute"`
		Arguments struct {
			Path   string   `json:"path"`
			Arg    []string `json:"arg"`
			Handle int64    `json:"handle"`
			Buf    string   `json:"buf-b64"`
		} `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(arg), &req); err != nil {
		t.Errorf("parse QGA command %q: %v", arg, err)
	}
	a := req.Arguments
	switch req.Execute {
	case "guest-file-open":
		f.mu.Lock()
		defer f.mu.Unlock()
		h := int64(1000 + len(f.opened))
		f.opened = append(f.opened, a.Path)
		f.handles[h] = a.Path
		f.files[a.Path] = ""
		return fmt.Sprintf(`{"return":%d}`, h)
	case "guest-file-write":
		data, _ := base64.StdEncoding.DecodeString(a.Buf)
		f.mu.Lock()
		f.writes++
		n := f.writes
		f.mu.Unlock()
		if f.firstWriteHeld && n == 1 {
			f.wait(t)
		}
		f.mu.Lock()
		f.files[f.handles[a.Handle]] = string(data)
		f.mu.Unlock()
		if n == 2 {
			close(f.secondWritten)
		}
		return fmt.Sprintf(`{"return":{"count":%d,"eof":false}}`, len(data))
	case "guest-exec":
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case a.Path == "/bin/rm" && len(a.Arg) == 3:
			delete(f.files, a.Arg[2])
			return `{"return":{"pid":1}}`
		case a.Path == "/bin/vbash" && len(a.Arg) == 1:
			if f.failExec {
				return `{"error":{"class":"GenericError","desc":"exec failed"}}`
			}
			if f.firstWriteHeld {
				f.mu.Unlock()
				f.wait(t)
				f.mu.Lock()
			}
			pid := int64(100 + len(f.ran))
			f.ran[pid] = f.files[a.Arg[0]]
			return fmt.Sprintf(`{"return":{"pid":%d}}`, pid)
		}
		t.Errorf("unexpected guest-exec %q", arg)
	}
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
		writeExecResult(conn, f.handle(t, arg), "", execSuccess)
	})
	return ts.URL
}

// should make each start run the script that the same dispatch wrote, also
// when the writes of two dispatches interleave: the first write lands after
// the second one, and both starts come after both writes.
func TestExecScript_EachDispatchRunsItsOwnScript(t *testing.T) {
	f := newFakeGuestFS()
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

	f.mu.Lock()
	defer f.mu.Unlock()
	for i, config := range configs {
		if ran := f.ran[pids[i]]; !strings.Contains(ran, config+"\n") {
			t.Errorf("dispatch of %q ran a script without its config:\n%s", config, ran)
		}
	}
	if len(f.opened) != 2 || f.opened[0] == f.opened[1] {
		t.Errorf("script files = %q, want two different files", f.opened)
	}
}

// should remove the script file when the start fails, so the file and the
// configuration in it do not stay in the guest.
func TestExecScript_RemovesScriptWhenStartFails(t *testing.T) {
	f := newFakeGuestFS()
	f.failExec = true
	p := New(qgaClients(t, f.server(t)), "vm1", "ns")
	if _, err := p.ExecScript(t.Context(), "set system host-name r1", "", true); err == nil {
		t.Fatal("ExecScript returned nil error, want the start error")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.opened) != 1 {
		t.Fatalf("script files = %q, want one", f.opened)
	}
	if _, ok := f.files[f.opened[0]]; ok {
		t.Errorf("script file %s still exists after the failed start", f.opened[0])
	}
}
