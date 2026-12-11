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
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tjjh89017/vrouter-operator/internal/provider/flavor"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// Guest is the guest agent of one VM as a provider reaches it: through
// virsh in the virt-launcher pod (KubeVirt) or through the PVE API
// (Proxmox).
type Guest interface {
	// Ping checks that the guest agent answers.
	Ping(ctx context.Context) error
	// StartCapture starts argv in the guest with its output captured and
	// returns the process ID. The commands of the readiness check only
	// read, so a provider may send the start again after a lost answer.
	StartCapture(ctx context.Context, argv []string) (int64, error)
	// ExecStatus reads the state of the process pid.
	ExecStatus(ctx context.Context, pid int64) (*providertypes.ExecStatus, error)
}

// CapturePollInterval is the wait between two status reads of a short guest
// command when the caller gives none.
const CapturePollInterval = 500 * time.Millisecond

// OSReleaseCommand reads /etc/os-release, whose ID field selects the guest
// OS flavor.
var OSReleaseCommand = []string{"/bin/cat", "/etc/os-release"}

// ServiceSubStateCommand prints the SubState of a systemd unit and exits 0.
// SubState tells active(exited) from active(running), which is-active does
// not.
func ServiceSubStateCommand(unit string) []string {
	return []string{"/usr/bin/systemctl", "show", "-p", "SubState", "--value", unit}
}

// RunCapture starts argv in the guest, reads its status every poll (zero
// means CapturePollInterval) until it exits, and returns its stdout. A
// process that does not exit normally with code 0 is an error, even when
// its output looks right.
func RunCapture(ctx context.Context, g Guest, argv []string, poll time.Duration) (string, error) {
	pid, err := g.StartCapture(ctx, argv)
	if err != nil {
		return "", err
	}
	for {
		st, err := g.ExecStatus(ctx, pid)
		if err != nil {
			return "", err
		}
		if st.Exited {
			if !st.Succeeded() {
				return "", &commandFailedError{exit: st.ExitText()}
			}
			return st.Stdout, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(cmp.Or(poll, CapturePollInterval)):
		}
	}
}

// commandFailedError reports a guest command that ran and did not exit
// normally with code 0.
type commandFailedError struct{ exit string }

func (e *commandFailedError) Error() string { return "guest-exec failed (" + e.exit + ")" }

// noFlavorError reports an /etc/os-release that was read but names no
// supported flavor.
type noFlavorError struct{ err error }

func (e *noFlavorError) Error() string { return e.err.Error() }
func (e *noFlavorError) Unwrap() error { return e.err }

// DetectFlavor reads /etc/os-release from the guest and resolves the guest
// OS flavor from its ID field. An ID without a flavor is an error, so an
// unknown guest is never checked with the unit of another flavor.
func DetectFlavor(ctx context.Context, g Guest, poll time.Duration) (flavor.Flavor, error) {
	out, err := RunCapture(ctx, g, OSReleaseCommand, poll)
	if err != nil {
		return nil, fmt.Errorf("read /etc/os-release: %w", err)
	}
	id := ParseOSReleaseID(out)
	if id == "" {
		return nil, &noFlavorError{err: errors.New("no ID field in /etc/os-release")}
	}
	fl, err := flavor.ByID(id)
	if err != nil {
		return nil, &noFlavorError{err: err}
	}
	return fl, nil
}

// CheckReady checks that the guest agent answers, detects the guest OS
// flavor, and then requires SubState "exited" of the router service unit of
// that flavor: the unit is a oneshot that runs to completion, so the router
// is ready when the unit has finished, not while it is active and running.
func CheckReady(ctx context.Context, g Guest, poll time.Duration) error {
	return CheckReadyOrDefault(ctx, g, poll, nil)
}

// CheckReadyOrDefault is CheckReady for a provider whose routers were checked
// with the unit of def before the flavor detection existed, so that a router
// that was ready before stays ready. When the read of /etc/os-release ran in
// the guest but gave no supported flavor (the command failed, for example on
// a missing file, or the file has no ID or an ID of no supported flavor), the
// router service unit of def is checked, and an error of that check says
// that the flavor was not detected and def was used. An error of the guest
// agent itself stays an error. A nil def is CheckReady.
func CheckReadyOrDefault(ctx context.Context, g Guest, poll time.Duration, def flavor.Flavor) error {
	if err := g.Ping(ctx); err != nil {
		return fmt.Errorf("QGA not responding: %w", err)
	}
	fl, err := DetectFlavor(ctx, g, poll)
	prefix := ""
	if err != nil {
		var failed *commandFailedError
		var unknown *noFlavorError
		if def == nil || (!errors.As(err, &failed) && !errors.As(err, &unknown)) {
			return fmt.Errorf("detect guest OS flavor: %w", err)
		}
		fl = def
		prefix = fmt.Sprintf("guest OS flavor not detected (%s), checked the default %s: ",
			providertypes.Truncate(err.Error(), providertypes.MaxEmbeddedText), def.RouterServiceUnit())
	}
	unit := fl.RouterServiceUnit()
	out, err := RunCapture(ctx, g, ServiceSubStateCommand(unit), poll)
	if err != nil {
		return fmt.Errorf("%sservice substate check: %w", prefix, err)
	}
	if substate := strings.TrimSpace(out); substate != "exited" {
		return fmt.Errorf("%s%s not ready (substate=%s)", prefix, unit,
			providertypes.Truncate(substate, providertypes.MaxEmbeddedText))
	}
	return nil
}

// ParseOSReleaseID returns the ID field of /etc/os-release content, without
// the quotes and the space around its value. It matches only the "ID=" key,
// never "ID_LIKE=".
func ParseOSReleaseID(content string) string {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "ID=") {
			continue
		}
		val := strings.TrimSpace(strings.TrimPrefix(line, "ID="))
		return strings.Trim(val, `"'`)
	}
	return ""
}
