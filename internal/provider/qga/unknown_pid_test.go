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

import "testing"

// should match only the whole description of the unknown-pid error, in the
// forms of QEMU before 8.2, of 8.2 and later, and with the number that a fix
// of the format would print.
func TestIsUnknownPID(t *testing.T) {
	for desc, want := range map[string]bool{
		"Invalid parameter 'pid'":           true,
		"PID ld does not exist":             true,
		"PID lld does not exist":            true,
		"PID 1234 does not exist":           true,
		"Invalid parameter 'handle'":        false,
		"Invalid parameter 'pid' at least":  false,
		"an Invalid parameter 'pid'":        false,
		"the PID ld does not exist":         false,
		"PID ld does not exist yet":         false,
		"PID  does not exist":               false,
		"PID 12 34 does not exist":          false,
		"Guest agent is not responding":     false,
		"":                                  false,
		"File descriptor not found":         false,
		"PID 1234 does not exist\nPID 1234": false,
	} {
		if got := IsUnknownPID(desc); got != want {
			t.Errorf("IsUnknownPID(%q) = %v, want %v", desc, got, want)
		}
	}
}
