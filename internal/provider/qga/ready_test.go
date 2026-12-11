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
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// fakeGuest answers each command with the stdout that out returns for its
// argv, after running polls status reads that report it still running.
type fakeGuest struct {
	pingErr error
	out     func(argv []string) string
	polls   int
	started [][]string
	reads   int
}

func (g *fakeGuest) Ping(context.Context) error { return g.pingErr }

func (g *fakeGuest) StartCapture(_ context.Context, argv []string) (int64, error) {
	g.started = append(g.started, argv)
	return int64(len(g.started)), nil
}

func (g *fakeGuest) ExecStatus(_ context.Context, pid int64) (*providertypes.ExecStatus, error) {
	g.reads++
	if g.reads <= g.polls {
		return &providertypes.ExecStatus{}, nil
	}
	return &providertypes.ExecStatus{Exited: true, Stdout: g.out(g.started[pid-1])}, nil
}

// routerOut answers the os-release read with id and the substate read of
// unit with substate; any other unit is "dead".
func routerOut(id, unit, substate string) func([]string) string {
	return func(argv []string) string {
		if slices.Equal(argv, OSReleaseCommand) {
			return "NAME=\"Router\"\nID=" + id + "\n"
		}
		if slices.Equal(argv, ServiceSubStateCommand(unit)) {
			return substate + "\n"
		}
		return "dead\n"
	}
}

// should check the router service unit of the flavor that /etc/os-release
// names.
func TestCheckReady_FlavorUnit(t *testing.T) {
	for id, unit := range map[string]string{"vyos": "vyos-router.service", "dozenos": "dozenos-router.service"} {
		g := &fakeGuest{out: routerOut(id, unit, "exited")}
		if err := CheckReady(t.Context(), g, time.Millisecond); err != nil {
			t.Fatalf("%s: CheckReady = %v, want nil", id, err)
		}
		if want := [][]string{OSReleaseCommand, ServiceSubStateCommand(unit)}; !slices.EqualFunc(g.started, want, slices.Equal) {
			t.Fatalf("%s: commands = %q, want %q", id, g.started, want)
		}
	}
}

// should refuse a guest without a known flavor before any substate read.
func TestCheckReady_NoFlavor(t *testing.T) {
	for _, tt := range []struct{ release, want string }{
		{"ID=debian\n", `detect guest OS flavor: unknown guest OS flavor ID "debian"`},
		{"ID_LIKE=debian\nNAME=x\n", "detect guest OS flavor: no ID field in /etc/os-release"},
	} {
		name := tt.release
		g := &fakeGuest{out: func([]string) string { return tt.release }}
		err := CheckReady(t.Context(), g, time.Millisecond)
		if err == nil || err.Error() != tt.want {
			t.Fatalf("%q: CheckReady = %v, want %q", name, err, tt.want)
		}
		if len(g.started) != 1 {
			t.Fatalf("%s: commands = %q, want only the os-release read", name, g.started)
		}
	}
}

// should stop at a failed ping and run no command.
func TestCheckReady_PingFails(t *testing.T) {
	g := &fakeGuest{pingErr: errors.New("agent down"), out: routerOut("vyos", "vyos-router.service", "exited")}
	err := CheckReady(t.Context(), g, time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "QGA not responding: agent down") {
		t.Fatalf("CheckReady = %v, want the ping error", err)
	}
	if len(g.started) != 0 {
		t.Fatalf("commands = %q, want none", g.started)
	}
}

// should report a substate other than "exited", cut to MaxEmbeddedText.
func TestCheckReady_SubstateNotExited(t *testing.T) {
	long := strings.Repeat("r", 10*providertypes.MaxEmbeddedText)
	g := &fakeGuest{out: routerOut("vyos", "vyos-router.service", long)}
	err := CheckReady(t.Context(), g, time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "vyos-router.service not ready (substate=rrr") {
		t.Fatalf("CheckReady = %.200v, want a not-ready error", err)
	}
	if n := len(err.Error()); n > 2*providertypes.MaxEmbeddedText {
		t.Fatalf("error text is %d bytes, want it bounded near %d", n, providertypes.MaxEmbeddedText)
	}
}

// should read the status again after the poll interval until the command
// exits.
func TestRunCapture_PollsUntilExit(t *testing.T) {
	g := &fakeGuest{polls: 2, out: func([]string) string { return "done" }}
	start := time.Now()
	out, err := RunCapture(t.Context(), g, []string{"/bin/true"}, time.Millisecond)
	if err != nil || out != "done" || g.reads != 3 {
		t.Fatalf("RunCapture = %q, %v after %d reads; want done, nil after 3", out, err, g.reads)
	}
	// Two waits of the default interval would take a second.
	if elapsed := time.Since(start); elapsed >= 2*CapturePollInterval-100*time.Millisecond {
		t.Fatalf("RunCapture took %v, want the 1ms interval of the caller", elapsed)
	}
}

// should end the polls when the context ends.
func TestRunCapture_ContextEnds(t *testing.T) {
	g := &fakeGuest{polls: 1 << 30, out: func([]string) string { return "" }}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := RunCapture(ctx, g, []string{"/bin/true"}, time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunCapture = %v, want the deadline", err)
	}
}
