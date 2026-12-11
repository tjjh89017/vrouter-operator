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
	"encoding/json"
	"testing"
	"time"
)

const testBootID = "6f1c1f4e-2b0a-4c39-9d4e-0c5a3b7e9f21"

// should read the boot ID from the first line and the uptime from the first
// field of the second line.
func TestParseBootID_Valid(t *testing.T) {
	tests := map[string]string{
		"cat output":        testBootID + "\n12345.67 23456.78\n",
		"no final newline":  testBootID + "\n12345.67 23456.78",
		"CRLF and spaces":   "  " + testBootID + " \r\n 12345.67 23456.78 \r\n",
		"upper-case hex ID": "6F1C1F4E-2B0A-4C39-9D4E-0C5A3B7E9F21\n12345.67 1.0\n",
	}
	for name, out := range tests {
		t.Run(name, func(t *testing.T) {
			id, uptime, err := ParseBootID(out)
			if err != nil {
				t.Fatalf("ParseBootID: %v", err)
			}
			if id != "6f1c1f4e-2b0a-4c39-9d4e-0c5a3b7e9f21" {
				t.Fatalf("id = %q, want the lower-case boot ID", id)
			}
			if want := 12345*time.Second + 670*time.Millisecond; uptime != want {
				t.Fatalf("uptime = %v, want %v", uptime, want)
			}
		})
	}
}

// should reject output that does not hold exactly a boot ID and an uptime, so
// that a broken read never looks like a new boot.
func TestParseBootID_Invalid(t *testing.T) {
	tests := map[string]string{
		"empty":                 "",
		"ID only":               testBootID + "\n",
		"uptime only":           "12345.67 23456.78\n",
		"short ID":              "6f1c1f4e-2b0a-4c39-9d4e\n1.0 1.0\n",
		"ID without dashes":     "6f1c1f4e2b0a4c399d4e0c5a3b7e9f21abcd\n1.0 1.0\n",
		"ID with non-hex":       "6f1c1f4e-2b0a-4c39-9d4e-0c5a3b7e9fzz\n1.0 1.0\n",
		"uptime not a number":   testBootID + "\nabc 1.0\n",
		"negative uptime":       testBootID + "\n-1.0 1.0\n",
		"infinite uptime":       testBootID + "\n+Inf 1.0\n",
		"not a number uptime":   testBootID + "\nNaN 1.0\n",
		"uptime past 100 years": testBootID + "\n1e300 1.0\n",
		"extra line":            testBootID + "\n1.0 1.0\nmore\n",
	}
	for name, out := range tests {
		t.Run(name, func(t *testing.T) {
			if id, uptime, err := ParseBootID(out); err == nil {
				t.Fatalf("ParseBootID = %q, %v; want an error", id, uptime)
			}
		})
	}
}

// should run one guest-exec of /bin/cat on the boot ID file and /proc/uptime,
// with captured output.
func TestBootIDCommand(t *testing.T) {
	var cmd struct {
		Execute   string `json:"execute"`
		Arguments struct {
			Path          string   `json:"path"`
			Arg           []string `json:"arg"`
			CaptureOutput bool     `json:"capture-output"`
		} `json:"arguments"`
	}
	arg := GuestExec(BootIDCommand, true)
	if err := json.Unmarshal([]byte(arg), &cmd); err != nil {
		t.Fatalf("the boot ID guest-exec is not JSON: %v", err)
	}
	if cmd.Execute != "guest-exec" || cmd.Arguments.Path != "/bin/cat" || !cmd.Arguments.CaptureOutput ||
		len(cmd.Arguments.Arg) != 2 || cmd.Arguments.Arg[0] != BootIDPath || cmd.Arguments.Arg[1] != "/proc/uptime" {
		t.Fatalf("boot ID guest-exec = %s", arg)
	}
}
