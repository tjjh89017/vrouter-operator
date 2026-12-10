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

package controller

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// applyTracker counts the requests in flight that only the VRouterConfig
// controller sends (agent ping, exec, exec-status and file-write), keyed by
// Proxmox server and VMID. Each reconcile sends its requests one after the
// other, so the number of keys with a request in flight is the number of
// VRouterConfig reconciles that talk to a router at that moment.
type applyTracker struct {
	mu sync.Mutex
	// exclusive makes two requests in flight for one key a violation. It
	// holds when each router has one VRouterConfig, because the workqueue
	// never gives one object to two workers.
	exclusive  bool
	inFlight   map[string]int
	maxActive  int
	violations []string
}

func newApplyTracker(exclusive bool) *applyTracker {
	return &applyTracker{exclusive: exclusive, inFlight: map[string]int{}}
}

func (t *applyTracker) enter(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.inFlight[key]++
	if t.exclusive && t.inFlight[key] > 1 {
		t.violations = append(t.violations, fmt.Sprintf("%s: %d requests in flight at once", key, t.inFlight[key]))
	}
	if n := len(t.inFlight); n > t.maxActive {
		t.maxActive = n
	}
}

func (t *applyTracker) leave(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.inFlight[key]--
	if t.inFlight[key] == 0 {
		delete(t.inFlight, key)
	}
}

func (t *applyTracker) violate(format string, args ...any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.violations = append(t.violations, fmt.Sprintf(format, args...))
}

func (t *applyTracker) result() (int, []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.maxActive, append([]string(nil), t.violations...)
}

// guestExec is one script run that the fake recorded: which config's script
// the file held when the run started.
type guestExec struct {
	pid    int64
	script string
}

// fakeProxmox is a Proxmox API that serves one cluster with one node. Each
// request waits a short random time, so reconciles of different objects
// overlap. It records, per VMID, every file-write and every script run.
type fakeProxmox struct {
	name    string
	node    string
	vmids   map[int]bool
	tracker *applyTracker

	srv *httptest.Server

	mu      sync.Mutex
	file    map[int]string
	writes  map[int][]string
	runs    map[int][]guestExec
	pidVMID map[int64]int
	nextPID int64
}

func newFakeProxmox(name, node string, vmids []int, tracker *applyTracker) *fakeProxmox {
	f := &fakeProxmox{
		name:    name,
		node:    node,
		vmids:   map[int]bool{},
		tracker: tracker,
		file:    map[int]string{},
		writes:  map[int][]string{},
		runs:    map[int][]guestExec{},
		pidVMID: map[int64]int{},
	}
	for _, id := range vmids {
		f.vmids[id] = true
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	return f
}

func (f *fakeProxmox) close() { f.srv.Close() }

var vmPathRE = regexp.MustCompile(`^/api2/json/nodes/([^/]+)/qemu/(\d+)/(.+)$`)

func (f *fakeProxmox) serve(w http.ResponseWriter, r *http.Request) {
	time.Sleep(time.Duration(2+rand.IntN(10)) * time.Millisecond)

	if r.URL.Path == "/api2/json/cluster/resources" {
		type vm struct {
			VMID   int     `json:"vmid"`
			Node   string  `json:"node"`
			Uptime float64 `json:"uptime"`
		}
		data := make([]vm, 0, len(f.vmids))
		for id := range f.vmids {
			data = append(data, vm{VMID: id, Node: f.node, Uptime: 1e6})
		}
		writeData(w, data)
		return
	}

	m := vmPathRE.FindStringSubmatch(r.URL.Path)
	if m == nil {
		f.fail(w, "unexpected path %s", r.URL.Path)
		return
	}
	vmid, _ := strconv.Atoi(m[2])
	if m[1] != f.node || !f.vmids[vmid] {
		f.fail(w, "request for node %q VMID %d, which this cluster does not have", m[1], vmid)
		return
	}
	op := m[3]
	if op == "status/current" {
		writeData(w, map[string]string{"status": "running"})
		return
	}

	key := fmt.Sprintf("%s/%d", f.name, vmid)
	f.tracker.enter(key)
	defer f.tracker.leave(key)
	time.Sleep(time.Duration(2+rand.IntN(10)) * time.Millisecond)

	switch op {
	case "agent/ping":
		writeData(w, map[string]string{})
	case "agent/file-write":
		f.fileWrite(w, r, vmid)
	case "agent/exec":
		f.exec(w, r, vmid)
	case "agent/exec-status":
		f.execStatus(w, r, vmid)
	default:
		f.fail(w, "unexpected operation %s", op)
	}
}

func (f *fakeProxmox) fileWrite(w http.ResponseWriter, r *http.Request, vmid int) {
	var body struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		f.fail(w, "file-write body: %v", err)
		return
	}
	script := hostNameOf(body.Content)

	f.mu.Lock()
	f.file[vmid] = script
	f.writes[vmid] = append(f.writes[vmid], script)
	f.mu.Unlock()
	writeData(w, map[string]string{})
}

func (f *fakeProxmox) exec(w http.ResponseWriter, r *http.Request, vmid int) {
	var body struct {
		Command []string `json:"command"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		f.fail(w, "exec body: %v", err)
		return
	}
	f.mu.Lock()
	f.nextPID++
	pid := int64(vmid)*100000 + f.nextPID
	f.pidVMID[pid] = vmid
	if len(body.Command) > 0 && body.Command[0] == "/bin/vbash" {
		f.runs[vmid] = append(f.runs[vmid], guestExec{pid: pid, script: f.file[vmid]})
	}
	f.mu.Unlock()
	writeData(w, map[string]int64{"pid": pid})
}

func (f *fakeProxmox) execStatus(w http.ResponseWriter, r *http.Request, vmid int) {
	pid, _ := strconv.ParseInt(r.URL.Query().Get("pid"), 10, 64)
	f.mu.Lock()
	owner, ok := f.pidVMID[pid]
	f.mu.Unlock()
	if !ok || owner != vmid {
		f.fail(w, "exec-status of pid %d on VMID %d, which did not start it", pid, vmid)
		return
	}
	writeData(w, map[string]any{
		"exited":   1,
		"exitcode": 0,
		"out-data": base64.StdEncoding.EncodeToString([]byte("exited\n")),
	})
}

func (f *fakeProxmox) fail(w http.ResponseWriter, format string, args ...any) {
	f.tracker.violate("%s: "+format, append([]any{f.name}, args...)...)
	http.Error(w, "unexpected request", http.StatusInternalServerError)
}

// scriptRuns returns a copy of the script runs recorded for vmid.
func (f *fakeProxmox) scriptRuns(vmid int) []guestExec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]guestExec(nil), f.runs[vmid]...)
}

// fileWrites returns a copy of the file-writes recorded for vmid.
func (f *fakeProxmox) fileWrites(vmid int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.writes[vmid]...)
}

func writeData(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

var hostNameRE = regexp.MustCompile(`host-name (\S+)`)

// hostNameOf returns the host name that a rendered apply script sets, which
// the tests use as the identity of the config that the script came from.
func hostNameOf(script string) string {
	if m := hostNameRE.FindStringSubmatch(script); m != nil {
		return strings.Trim(m[1], `"'`)
	}
	return "<no host-name>"
}
