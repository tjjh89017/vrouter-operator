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

package controller

import "slices"

// fakeOSRelease is the /etc/os-release of the guest of the fake routers. Its
// ID names a supported guest flavor, so a readiness check that detects the
// flavor first finds one.
const fakeOSRelease = "NAME=\"VyOS\"\nID=vyos\nVERSION_ID=1.5\n"

// fakeGuestOutput returns the stdout of a guest command of a ready router:
// the os-release file for the flavor detection, and "exited" for every other
// command, which is the SubState of the router service unit of every flavor.
// A command whose output nobody reads gets the same text.
func fakeGuestOutput(command []string) string {
	if slices.Contains(command, "/etc/os-release") {
		return fakeOSRelease
	}
	return "exited\n"
}
