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

package qga

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// BootIDPath is the Linux file that holds a random UUID the kernel makes at
// each boot. A guest clock step, a live migration of the VM or a restart of
// the guest agent does not change it.
const BootIDPath = "/proc/sys/kernel/random/boot_id"

// CmdExecBootID reads the boot ID and /proc/uptime in one guest-exec, so both
// values come from the same boot. The first field of /proc/uptime counts the
// seconds since that boot on CLOCK_BOOTTIME, which a guest clock step does
// not move.
const CmdExecBootID = `{"execute":"guest-exec","arguments":{"path":"/bin/cat","arg":["` +
	BootIDPath + `","/proc/uptime"],"capture-output":true}}`

// maxUptime bounds a parsed uptime far above any real one, so that the
// conversion to a time.Duration cannot overflow.
const maxUptime = 100 * 365 * 24 * time.Hour

// ParseBootID parses the output of CmdExecBootID: a boot ID line and a
// /proc/uptime line. It returns the boot ID in lower case and the uptime.
func ParseBootID(out string) (string, time.Duration, error) {
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(out, "\r", "")), "\n")
	if len(lines) != 2 {
		return "", 0, fmt.Errorf("boot ID output has %d lines, want 2", len(lines))
	}
	id := strings.ToLower(strings.TrimSpace(lines[0]))
	if !isUUID(id) {
		return "", 0, fmt.Errorf("boot ID %q is not a UUID", providertypes.Truncate(id, providertypes.MaxEmbeddedText))
	}
	fields := strings.Fields(lines[1])
	if len(fields) == 0 {
		return "", 0, fmt.Errorf("empty /proc/uptime line")
	}
	seconds, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || math.IsNaN(seconds) || seconds < 0 || seconds > maxUptime.Seconds() {
		return "", 0, fmt.Errorf("uptime %q is not a number of seconds in range", providertypes.Truncate(fields[0], providertypes.MaxEmbeddedText))
	}
	return id, time.Duration(seconds * float64(time.Second)), nil
}

// isUUID reports whether s has the 8-4-4-4-12 hex form of a UUID.
func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
	}
	return true
}
