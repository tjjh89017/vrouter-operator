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

import "regexp"

// unknownPIDDesc matches the description that newer guest agents give.
// QEMU 8.2 and later build it as "PID " PRId64 " does not exist" without a
// conversion, so the text holds the format letters ("ld", "lld") instead of
// the number; a later fix would print the number.
var unknownPIDDesc = regexp.MustCompile(`^PID [0-9A-Za-z]+ does not exist$`)

// IsUnknownPID reports whether desc, the description of a guest agent error
// to guest-exec-status, says that the agent does not know the process ID.
// The agent forgets a process when it restarts (also with a guest reboot) and
// when it reported the process as exited once, so the result of that process
// can never be read again. QEMU before 8.2 answers "Invalid parameter 'pid'"
// (QERR_INVALID_PARAMETER in qga/commands.c); 8.2 and later answer "PID ...
// does not exist". The class of both is GenericError, which every other
// failure of the command has too, so only the description tells them apart.
func IsUnknownPID(desc string) bool {
	return desc == "Invalid parameter 'pid'" || unknownPIDDesc.MatchString(desc)
}
