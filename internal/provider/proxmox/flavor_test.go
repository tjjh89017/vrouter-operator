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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// routerGuest is a fake PVE guest agent API for the readiness check: it runs
// cat of /etc/os-release and systemctl show of a unit's SubState. A unit that
// is not in substates is "dead", which systemctl prints for a unit that does
// not exist.
type routerGuest struct {
	osRelease string
	substates map[string]string
	mu        sync.Mutex
	commands  [][]string
}

func (g *routerGuest) executed() [][]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.commands)
}

func (g *routerGuest) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	base := fmt.Sprintf("/api2/json/nodes/%s/qemu/%d/agent/", testNode, testVMID)
	mux.HandleFunc(base+"ping", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":{}}`))
	})
	mux.HandleFunc(base+"exec", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Command []string `json:"command"`
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("agent/exec body %q: %v", body, err)
		}
		g.mu.Lock()
		g.commands = append(g.commands, req.Command)
		pid := len(g.commands)
		g.mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"data":{"pid":%d}}`, pid)
	})
	mux.HandleFunc(base+"exec-status", func(w http.ResponseWriter, r *http.Request) {
		pid, _ := strconv.Atoi(r.URL.Query().Get("pid"))
		g.mu.Lock()
		cmd := g.commands[pid-1]
		g.mu.Unlock()
		switch {
		case slices.Equal(cmd, []string{"/bin/cat", "/etc/os-release"}):
			_, _ = w.Write(execStatusResponse(true, 0, g.osRelease, ""))
		case len(cmd) == 6 && cmd[0] == "/usr/bin/systemctl" && strings.Join(cmd[1:5], " ") == "show -p SubState --value":
			substate, ok := g.substates[cmd[5]]
			if !ok {
				substate = "dead"
			}
			_, _ = w.Write(execStatusResponse(true, 0, substate+"\n", ""))
		default:
			t.Errorf("unexpected guest command %q", cmd)
			_, _ = w.Write(execStatusResponse(true, 127, "", "not found"))
		}
	})
	return mux
}

// should detect the router flavor of the guest from /etc/os-release and wait
// for the router service unit of that flavor, as the KubeVirt provider does,
// so a router of each supported flavor becomes ready.
func TestCheckReady_UsesTheUnitOfTheGuestFlavor(t *testing.T) {
	for _, tt := range []struct{ id, unit string }{
		{"vyos", "vyos-router.service"},
		{"dozenos", "dozenos-router.service"},
	} {
		t.Run(tt.id, func(t *testing.T) {
			g := &routerGuest{
				osRelease: "NAME=\"Router\"\nID=" + tt.id + "\nID_LIKE=debian\n",
				substates: map[string]string{tt.unit: "exited"},
			}
			p, srv := newCachedNodeProvider(g.handler(t))
			defer srv.Close()
			if err := p.CheckReady(context.Background()); err != nil {
				t.Fatalf("CheckReady() = %v, want nil; guest commands %q", err, g.executed())
			}
		})
	}
}

// should refuse readiness for a guest whose /etc/os-release names no
// supported flavor, without guessing a unit.
func TestCheckReady_UnknownFlavorIsNotReady(t *testing.T) {
	g := &routerGuest{osRelease: "ID=debian\n", substates: map[string]string{"vyos-router.service": "exited"}}
	p, srv := newCachedNodeProvider(g.handler(t))
	defer srv.Close()
	err := p.CheckReady(context.Background())
	if err == nil || !strings.Contains(err.Error(), `unknown guest OS flavor ID "debian"`) {
		t.Fatalf("CheckReady() = %v, want the unknown flavor error", err)
	}
	if got := g.executed(); len(got) != 1 {
		t.Fatalf("guest commands = %q, want only the os-release read", got)
	}
}
