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

func TestExitResult(t *testing.T) {
	zero, three, nine := 0, 3, 9
	tests := map[string]struct {
		exitCode, signal *int
		code, sig        int
	}{
		"normal exit 0":        {exitCode: &zero, code: 0},
		"normal exit 3":        {exitCode: &three, code: 3},
		"killed by signal":     {signal: &nine, code: -1, sig: 9},
		"neither field is set": {code: -1},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			code, sig := ExitResult(tc.exitCode, tc.signal)
			if code != tc.code || sig != tc.sig {
				t.Fatalf("ExitResult = (%d, %d), want (%d, %d)", code, sig, tc.code, tc.sig)
			}
		})
	}
}
