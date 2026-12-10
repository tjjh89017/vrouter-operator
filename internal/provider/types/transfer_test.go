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

package types

import "testing"

// should name a transfer failure only for a normal exit with code 97 and a
// stderr line equal to one of the markers.
func TestExecStatus_TransferFailure(t *testing.T) {
	cases := map[string]struct {
		status ExecStatus
		want   bool
	}{
		"rebuild marker": {ExecStatus{Exited: true, ExitCode: 97,
			Stderr: "cat: x: No such file or directory\n" + TransferRebuildFailedMarker + "\n"}, true},
		"mismatch marker, CRLF":  {ExecStatus{Exited: true, ExitCode: 97, Stderr: TransferMismatchMarker + "\r\n"}, true},
		"marker without newline": {ExecStatus{Exited: true, ExitCode: 97, Stderr: TransferMismatchMarker}, true},
		"other exit code":        {ExecStatus{Exited: true, ExitCode: 1, Stderr: TransferMismatchMarker + "\n"}, false},
		"signal":                 {ExecStatus{Exited: true, ExitCode: 97, Signal: 9, Stderr: TransferMismatchMarker}, false},
		"not exited":             {ExecStatus{ExitCode: 97, Stderr: TransferMismatchMarker}, false},
		"no marker":              {ExecStatus{Exited: true, ExitCode: 97, Stderr: "custom check failed\n"}, false},
		"marker in a line":       {ExecStatus{Exited: true, ExitCode: 97, Stderr: "x " + TransferRebuildFailedMarker}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			why, got := tc.status.TransferFailure()
			if got != tc.want || (got && why == "") {
				t.Fatalf("TransferFailure() = %q, %v; want %v", why, got, tc.want)
			}
		})
	}
}
