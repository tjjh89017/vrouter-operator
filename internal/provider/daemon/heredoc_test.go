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

package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	controlpb "github.com/tjjh89017/vrouter-daemon/gen/go/controlpb"

	"github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// heredocCases are configs with a line that ends the agent's here-document
// (wantLine is its number) and harmless configs (wantLine 0).
var heredocCases = []struct {
	name     string
	config   string
	wantLine int
}{
	{"line in the middle", "set a\nVYOS_CONFIG_EOF\necho INJECTED", 2},
	{"first line", "VYOS_CONFIG_EOF\necho INJECTED", 1},
	{"last line without a newline", "set a\nVYOS_CONFIG_EOF", 2},
	{"last line with a newline", "set a\nVYOS_CONFIG_EOF\n", 2},
	{"NUL byte inside", "set a\nVYOS_CONFIG\x00_EOF\necho INJECTED", 2},
	{"NUL bytes around", "\x00VYOS_CONFIG_EOF\x00\necho INJECTED", 1},
	{"leading space", "set a\n VYOS_CONFIG_EOF\necho INJECTED", 0},
	{"leading tab", "set a\n\tVYOS_CONFIG_EOF\necho INJECTED", 0},
	{"trailing space", "set a\nVYOS_CONFIG_EOF \necho INJECTED", 0},
	{"carriage return", "set a\r\nVYOS_CONFIG_EOF\r\necho INJECTED", 0},
	{"prefix", "set a\nxVYOS_CONFIG_EOF\necho INJECTED", 0},
	{"suffix", "set a\nVYOS_CONFIG_EOFx\necho INJECTED", 0},
	{"inside a value", "set system login banner pre-login 'VYOS_CONFIG_EOF'\necho INJECTED", 0},
	{"NUL byte between other text", "set a\nx\x00VYOS_CONFIG_EOF\necho INJECTED", 0},
}

func TestAgentHeredocEnd(t *testing.T) {
	for _, tc := range heredocCases {
		if got := agentHeredocEnd(tc.config); got != tc.wantLine {
			t.Errorf("%s: line %d, want %d", tc.name, got, tc.wantLine)
		}
	}
}

// should match what a shell does with the here-document of the agent's
// apply script: run each config inside it, with "cat" in place of "load".
// When a config line ends the here-document early, the shell runs the
// script's own delimiter line as a command, which is not found, so the
// script fails.
func TestAgentHeredocEnd_MatchesShell(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	dir := t.TempDir()
	for _, tc := range heredocCases {
		script := "cat <<'" + agentConfigDelimiter + "'\n" + tc.config + "\n" + agentConfigDelimiter + "\n"
		path := filepath.Join(dir, "apply.sh")
		if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/sh", path)
		cmd.Dir = dir
		out, err := cmd.Output()
		var exitErr *exec.ExitError
		if err != nil && !errors.As(err, &exitErr) {
			t.Fatalf("%s: run /bin/sh: %v", tc.name, err)
		}
		endedEarly := err != nil
		if ranEcho := slices.Contains(strings.Split(string(out), "\n"), "INJECTED"); ranEcho && !endedEarly {
			t.Fatalf("%s: echo ran but the script did not fail", tc.name)
		}
		if endedEarly != (agentHeredocEnd(tc.config) > 0) {
			t.Errorf("%s: here-document ended early in the shell: %v; agentHeredocEnd gives %d",
				tc.name, endedEarly, agentHeredocEnd(tc.config))
		}
	}
}

// should not send a config with a line that ends the agent's here-document,
// and give a final rejection that names the cause without the config.
func TestExecScript_RefusesHeredocEnd(t *testing.T) {
	var calls atomic.Int32
	client := &fakeControlServiceClient{
		applyConfigFn: func(context.Context, *controlpb.ApplyConfigRequest) (*controlpb.ApplyConfigResponse, error) {
			calls.Add(1)
			return &controlpb.ApplyConfigResponse{Success: true}, nil
		},
	}
	p := &Provider{client: client, agentID: "agent-1", timeoutSeconds: 60}

	for _, tc := range heredocCases {
		config := "set secret-value\n" + tc.config
		pid, err := p.ExecScript(context.Background(), config, "", true)
		if err != nil {
			t.Fatalf("%s: ExecScript: %v", tc.name, err)
		}
		before := calls.Load()
		_, err = waitForExecDone(t, p, pid, 5*time.Second)
		if tc.wantLine == 0 {
			if err != nil {
				t.Errorf("%s: error %v, want the config sent", tc.name, err)
			}
			continue
		}
		if !errors.Is(err, types.ErrApplyRejected) {
			t.Fatalf("%s: error %v, want ErrApplyRejected", tc.name, err)
		}
		if calls.Load() != before {
			t.Errorf("%s: ApplyConfig was called", tc.name)
		}
		msg := err.Error()
		if !strings.Contains(msg, "here-document") || !strings.Contains(msg, agentConfigDelimiter) ||
			strings.Contains(msg, "secret-value") || strings.Contains(msg, "INJECTED") {
			t.Errorf("%s: message %q, want the cause without the config", tc.name, msg)
		}
	}
	if n := calls.Load(); n != 8 {
		t.Errorf("ApplyConfig calls = %d, want 8, one per harmless config", n)
	}
}

// should send commands with a line equal to the delimiter: the agent writes
// commands as plain lines of its script, not into the here-document.
func TestExecScript_DelimiterInCommandsIsSent(t *testing.T) {
	var got string
	client := &fakeControlServiceClient{
		applyConfigFn: func(_ context.Context, in *controlpb.ApplyConfigRequest) (*controlpb.ApplyConfigResponse, error) {
			got = string(in.ConfigPayload)
			return &controlpb.ApplyConfigResponse{Success: true}, nil
		},
	}
	p := &Provider{client: client, agentID: "agent-1", timeoutSeconds: 60}
	pid, err := p.ExecScript(context.Background(), "set a", "set b\nVYOS_CONFIG_EOF", true)
	if err != nil {
		t.Fatalf("ExecScript: %v", err)
	}
	if _, err := waitForExecDone(t, p, pid, 5*time.Second); err != nil {
		t.Fatalf("GetExecStatus: %v", err)
	}
	if !strings.Contains(got, `"commands":"set b\nVYOS_CONFIG_EOF"`) {
		t.Fatalf("payload %s, want the commands sent", got)
	}
}
