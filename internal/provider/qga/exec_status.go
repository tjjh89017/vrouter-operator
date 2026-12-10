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

// ExitResult converts the exitcode and signal fields of an exited
// guest-exec-status reply into an exit code and a signal number. QGA sets
// exitcode only for a normal exit and signal only for a process that a signal
// ended (qga/commands.c, WIFEXITED / WIFSIGNALED), so a missing exitcode must
// not read as 0: it gives exit code -1.
func ExitResult(exitCode, signal *int) (code, sig int) {
	code = -1
	if exitCode != nil {
		code = *exitCode
	}
	if signal != nil {
		sig = *signal
	}
	return code, sig
}
