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
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

const bootIDOutput = "6f1c1f4e-2b0a-4c39-9d4e-0c5a3b7e9f21\n300.50 900.00\n"

// bootIDGuest answers the boot ID guest-exec with pid 9 and its status with
// out as the stdout of an exit with code.
func bootIDGuest(out string, code int) *fakeQGA {
	status := `{"return":{"exited":true,"exitcode":` + strconv.Itoa(code) +
		`,"out-data":"` + base64.StdEncoding.EncodeToString([]byte(out)) + `"}}`
	return &fakeQGA{reply: func(execute string) string {
		if execute == "guest-exec" {
			return `{"return":{"pid":9}}`
		}
		return status
	}}
}

// should read the boot ID with one guest-exec and one guest-exec-status, and
// place the boot at the operator time of the read minus the guest uptime.
func TestBootID_OneGuestCall(t *testing.T) {
	var _ providertypes.BootIdentifier = (*Provider)(nil)

	f := bootIDGuest(bootIDOutput, 0)
	p := New(qgaClients(t, f.server(t)), "vm1", "ns")
	before := time.Now()
	id, bootTime, err := p.BootID(t.Context())
	after := time.Now()
	if err != nil {
		t.Fatalf("BootID: %v", err)
	}
	if id != "6f1c1f4e-2b0a-4c39-9d4e-0c5a3b7e9f21" {
		t.Fatalf("id = %q", id)
	}
	uptime := 300*time.Second + 500*time.Millisecond
	if bootTime.Before(before.Add(-uptime)) || bootTime.After(after.Add(-uptime)) {
		t.Fatalf("bootTime = %v, want between %v and %v", bootTime, before.Add(-uptime), after.Add(-uptime))
	}
	if got, want := f.executed(), []string{"guest-exec", "guest-exec-status"}; !slices.Equal(got, want) {
		t.Fatalf("QGA commands = %v, want %v", got, want)
	}
}

// should take the operator time for the boot time from the clock of the
// provider after the guest answered, so the boot time is that time minus the
// uptime exactly.
func TestBootID_TimeAfterTheRead(t *testing.T) {
	sent := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	answered := sent.Add(7 * time.Second)
	var now atomic.Pointer[time.Time]
	now.Store(&sent)
	inner := bootIDGuest(bootIDOutput, 0).reply
	f := &fakeQGA{reply: func(execute string) string {
		if execute == "guest-exec-status" {
			now.Store(&answered)
		}
		return inner(execute)
	}}
	p := New(qgaClients(t, f.server(t)), "vm1", "ns")
	p.now = func() time.Time { return *now.Load() }
	_, bootTime, err := p.BootID(t.Context())
	if err != nil {
		t.Fatalf("BootID: %v", err)
	}
	if want := answered.Add(-(300*time.Second + 500*time.Millisecond)); !bootTime.Equal(want) {
		t.Fatalf("bootTime = %v, want %v", bootTime, want)
	}
}

// should report a failed read as an error, never as a boot ID.
func TestBootID_FailedRead(t *testing.T) {
	tests := map[string]*fakeQGA{
		"agent not answering": {reply: func(string) string {
			return `{"error":{"class":"GenericError","desc":"Guest agent is not responding"}}`
		}},
		"cat failed":     bootIDGuest("", 1),
		"garbled output": bootIDGuest("not a boot id\n", 0),
	}
	for name, f := range tests {
		t.Run(name, func(t *testing.T) {
			p := New(qgaClients(t, f.server(t)), "vm1", "ns")
			if id, _, err := p.BootID(t.Context()); err == nil {
				t.Fatalf("BootID = %q, want an error", id)
			}
		})
	}
}
