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
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGuestFS is a PVE agent API with a guest file system: it records the
// files that agent/file-write creates and the script that each agent/exec of
// /bin/vbash runs.
type fakeGuestFS struct {
	mu      sync.Mutex
	files   map[string]string
	written []string
	ran     map[int64]string
	// holdFirstWrite holds the first write until the second write is done,
	// and holds every start until both writes are done.
	holdFirstWrite bool
	secondWritten  chan struct{}
	failExec       bool
}

func newFakeGuestFS() *fakeGuestFS {
	return &fakeGuestFS{
		files:         make(map[string]string),
		ran:           make(map[int64]string),
		secondWritten: make(chan struct{}),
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
		var payload struct {
			File    string `json:"file"`
			Content string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode file-write payload: %v", err)
		}
		f.mu.Lock()
		f.written = append(f.written, payload.File)
		n := len(f.written)
		f.mu.Unlock()
		if f.holdFirstWrite && n == 1 {
			f.wait(t)
		}
		f.mu.Lock()
		f.files[payload.File] = payload.Content
		f.mu.Unlock()
		if n == 2 {
			close(f.secondWritten)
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
		c := payload.Command
		switch {
		case len(c) == 4 && c[0] == "/bin/rm":
			f.mu.Lock()
			delete(f.files, c[3])
			f.mu.Unlock()
			_, _ = w.Write([]byte(`{"data":{"pid":1}}`))
		case len(c) == 2 && c[0] == "/bin/vbash":
			if f.failExec {
				http.Error(w, "exec failed", http.StatusInternalServerError)
				return
			}
			if f.holdFirstWrite {
				f.wait(t)
			}
			f.mu.Lock()
			pid := int64(100 + len(f.ran))
			f.ran[pid] = f.files[c[1]]
			f.mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"data":{"pid":%d}}`, pid)
		default:
			t.Errorf("unexpected agent/exec command %q", c)
		}
	})
	return mux
}

// should make each start run the script that the same dispatch wrote, also
// when the writes of two dispatches interleave: the first write lands after
// the second one, and both starts come after both writes.
func TestExecScript_EachDispatchRunsItsOwnScript(t *testing.T) {
	f := newFakeGuestFS()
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

	f.mu.Lock()
	defer f.mu.Unlock()
	for i, config := range configs {
		if ran := f.ran[pids[i]]; !strings.Contains(ran, config+"\n") {
			t.Errorf("dispatch of %q ran a script without its config:\n%s", config, ran)
		}
	}
	if len(f.written) != 2 || f.written[0] == f.written[1] {
		t.Errorf("script files = %q, want two different files", f.written)
	}
}

// should remove the script file when the start fails, so the file and the
// configuration in it do not stay in the guest.
func TestExecScript_RemovesScriptWhenStartFails(t *testing.T) {
	f := newFakeGuestFS()
	f.failExec = true
	p, srv := newCachedNodeProvider(f.handler(t))
	defer srv.Close()
	if _, err := p.ExecScript(t.Context(), "set system host-name r1", "", true); err == nil {
		t.Fatal("ExecScript returned nil error, want the start error")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.written) != 1 {
		t.Fatalf("script files = %q, want one", f.written)
	}
	if _, ok := f.files[f.written[0]]; ok {
		t.Errorf("script file %s still exists after the failed start", f.written[0])
	}
}
