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

// Package qga defines shared QEMU Guest Agent command templates and constants
// used by all provider implementations.
package qga

// QGA JSON command templates. Dynamic fields are filled with fmt.Sprintf
// where placeholders (%q, %d) are present.
const (
	CmdPing = `{"execute":"guest-ping"}`

	CmdFileOpen  = `{"execute":"guest-file-open","arguments":{"path":%q,"mode":"w"}}`
	CmdFileWrite = `{"execute":"guest-file-write","arguments":{"handle":%d,"buf-b64":%q}}`
	CmdFileClose = `{"execute":"guest-file-close","arguments":{"handle":%d}}`

	// CmdExecServiceSubState queries the SubState of a systemd service.
	// The command exits 0 and prints the SubState string (e.g. "exited", "running").
	// Use this instead of "is-active" to distinguish active(exited) from active(running).
	CmdExecServiceSubState = `{"execute":"guest-exec","arguments":{"path":"/usr/bin/systemctl","arg":["show","-p","SubState","--value",%q],"capture-output":true}}`
	// CmdExecScript runs /bin/vbash with the given script path, capturing output.
	CmdExecScript = `{"execute":"guest-exec","arguments":{"path":"/bin/vbash","arg":[%q],"capture-output":true}}`
	// CmdExecOSRelease reads /etc/os-release from the guest, capturing output.
	// Its ID= field selects the guest OS flavor (see internal/provider/flavor).
	CmdExecOSRelease = `{"execute":"guest-exec","arguments":{"path":"/bin/cat","arg":["/etc/os-release"],"capture-output":true}}`

	CmdExecStatus = `{"execute":"guest-exec-status","arguments":{"pid":%d}}`
)

// VyOSService is the systemd service that must be active before config can be applied.
const VyOSService = "vyos-router.service"

// CmdExecRemoveFile removes one guest file with rm, without capturing output.
const CmdExecRemoveFile = `{"execute":"guest-exec","arguments":{"path":"/bin/rm","arg":["-f","--",%q]}}`

// Apply script files on the router. Each dispatch writes its own file,
// ScriptDir/ScriptPrefix<random hex>.sh, and the script removes it when it starts.
//
// guest-file-open creates a file with mode 0666 whatever the umask, so only
// the directory keeps other local users from reading the configuration in the
// file or changing the script before it runs. /root is owned by root with
// mode 0700; /tmp and /run let every user reach the file.
const (
	ScriptDir    = "/root"
	ScriptPrefix = "vrouter-apply-"
	ScriptSuffix = ".sh"
)

// LegacyScriptPath is the fixed file that releases before per-dispatch names
// wrote. The stale-file sweep of the apply script removes it.
const LegacyScriptPath = "/tmp/vrouter-apply.sh"

// StaleScriptMinutes is the age after which the apply script removes a script
// file that no run removed. A provider starts its script within seconds of the
// write, so a file this old belongs to a dispatch that never started.
const StaleScriptMinutes = 60

// ApplyLockPath is the lock file of the guest lock that keeps two apply runs
// from overlapping on one router. /run is a tmpfs that only root can write,
// so the lock file goes away on a reboot, with every run that held it.
const ApplyLockPath = "/run/vrouter-apply.lock"
