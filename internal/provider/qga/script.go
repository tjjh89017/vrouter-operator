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
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path"
	"strings"
	"text/template"

	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// heredocDelimiterPrefix is the stable, human-readable prefix for the config
// heredoc delimiter. A random suffix is appended per render so the delimiter
// cannot be predicted and embedded in the config to break out of the heredoc.
const heredocDelimiterPrefix = "VROUTER_CONFIG_EOF_"

// delimiterRandom fills the random part of a heredoc delimiter. Tests
// replace it to force a collision with a config line.
var delimiterRandom = rand.Read

// heredocDelimiterAttempts bounds how many times we grow the random suffix
// while trying to find a delimiter that does not collide with the config.
const heredocDelimiterAttempts = 8

// applyScriptTmpl renders the apply script.
//
// The first run, as root, re-runs the script as the group vyattacfg under the
// guest lock: flock -n gives up at once with BusyExitCode when another apply
// run holds the lock, so that run loads nothing. With -o flock keeps the lock
// descriptor to itself, so a process that the commit starts and that outlives
// the run does not hold the lock; flock releases it when the re-run ends,
// also when the re-run is killed. The lock file is created mode 0600 in a
// directory that only root can write, so no other local user can open it to
// hold the lock or replace it.
//
// The re-run removes the script file when it starts, so after flock returns
// the first run tells the two meanings of BusyExitCode apart: a file that is
// still there means the re-run never started and flock gave up, and the first
// run removes the file; a removed file means the re-run exited with
// BusyExitCode itself, for example through exit in the commands section, and
// the first run turns that into 1. The config commands stay at the top level
// of the re-run: the script framework defines them as aliases when it is
// sourced, and the shell expands an alias only in a command it parses after
// that, so a compound command around them would not find them.
//
// The re-run removes its own file first: the shell reads the script through
// the descriptor it opened, so the run goes on, and the configuration in the
// file leaves the disk even if the run is killed later. It then removes script
// files and part files of dispatches that never started, and the legacy fixed
// file, once they are StaleScriptMinutes old.
var applyScriptTmpl = template.Must(template.New("apply").Parse(`#!/bin/vbash
if [ "$(id -g -n)" != 'vyattacfg' ] ; then
    (umask 077 && : >> '{{ .LockPath }}')
    flock -n -o -E {{ .BusyExitCode }} '{{ .LockPath }}' sg vyattacfg -c "/bin/vbash $(readlink -f $0) $@"
    rc=$?
    if [ -e "$0" ] ; then
        rm -f -- "$0"
    elif [ $rc -eq {{ .BusyExitCode }} ] ; then
        rc=1
    fi
    exit $rc
fi
rm -f -- "$0"
find '{{ .ScriptDir }}' '{{ .LegacyDir }}' -maxdepth 1 -type f \( -path '{{ .ScriptGlob }}'{{ if .PartGlob }} -o -path '{{ .PartGlob }}'{{ end }} -o -path '{{ .LegacyPath }}' \) -mmin +{{ .StaleMinutes }} -delete 2>/dev/null
source /opt/vyatta/etc/functions/script-template
configure

# --- config section ---
{{- if .Config }}
load /dev/stdin <<'{{ .Delimiter }}'
{{ .Config }}
{{ .Delimiter }}
{{- else }}
load /opt/vyatta/etc/config.boot.default
{{- end }}

# --- commands section (optional) ---
{{- if .Commands }}
{{ .Commands }}
{{- end }}

commit
{{- if .Save }}
save
{{- end }}
`))

type scriptData struct {
	Config    string
	Commands  string
	Save      bool
	Delimiter string
	scriptFiles
}

// scriptFiles names the guest files that the script removes when it starts,
// and the lock file of its guest lock.
type scriptFiles struct {
	LockPath     string
	BusyExitCode int
	ScriptDir    string
	ScriptGlob   string
	PartGlob     string
	LegacyDir    string
	LegacyPath   string
	StaleMinutes int
}

// guestScriptFiles are the script files on the router.
var guestScriptFiles = scriptFiles{
	LockPath:     ApplyLockPath,
	BusyExitCode: providertypes.ApplyBusyExitCode,
	ScriptDir:    ScriptDir,
	ScriptGlob:   path.Join(ScriptDir, ScriptPrefix+"*"+ScriptSuffix),
	PartGlob:     path.Join(ScriptDir, ScriptPrefix+"*"+PartSuffix),
	LegacyDir:    path.Dir(LegacyScriptPath),
	LegacyPath:   LegacyScriptPath,
	StaleMinutes: StaleScriptMinutes,
}

// NewScriptPath returns a new guest path for the apply script of one dispatch.
// The random part keeps two dispatches, of one config or of two configs on one
// router, from writing or running the same file.
func NewScriptPath() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generating script file name: %w", err)
	}
	return path.Join(ScriptDir, ScriptPrefix+hex.EncodeToString(buf)+ScriptSuffix), nil
}

// heredocDelimiter returns a random, unpredictable delimiter that is guaranteed
// not to appear as a standalone line inside config. The config is untrusted
// (rendered from lower-privileged user params), so a fixed delimiter would let a
// crafted line close the heredoc early and run the remainder as root. We derive
// the delimiter from crypto/rand and, on the astronomically unlikely chance it
// still collides with a config line, grow the random suffix and retry.
func heredocDelimiter(config string) (string, error) {
	// Index the config lines once so each candidate is an O(1) lookup.
	lines := make(map[string]struct{})
	for _, line := range strings.Split(config, "\n") {
		lines[line] = struct{}{}
	}

	size := 16
	for attempt := 0; attempt < heredocDelimiterAttempts; attempt++ {
		buf := make([]byte, size)
		if _, err := delimiterRandom(buf); err != nil {
			return "", fmt.Errorf("generating heredoc delimiter: %w", err)
		}
		candidate := heredocDelimiterPrefix + hex.EncodeToString(buf)
		if _, collides := lines[candidate]; !collides {
			return candidate, nil
		}
		size *= 2
	}
	return "", fmt.Errorf("unable to generate collision-free heredoc delimiter after %d attempts", heredocDelimiterAttempts)
}

// RenderScript renders the apply script that a provider writes whole in one
// guest call. Its stale-file sweep does not name part files, so the script
// is the one that providers wrote before transfers in parts existed.
func RenderScript(config, commands string, save bool) ([]byte, error) {
	files := guestScriptFiles
	files.PartGlob = ""
	return renderScript(config, commands, save, files)
}

// RenderTransferScript renders the apply script that a provider sends as a
// transfer in parts. Its stale-file sweep also removes part files that no
// start removed.
func RenderTransferScript(config, commands string, save bool) ([]byte, error) {
	return renderScript(config, commands, save, guestScriptFiles)
}

func renderScript(config, commands string, save bool, files scriptFiles) ([]byte, error) {
	delimiter, err := heredocDelimiter(config)
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	if err := applyScriptTmpl.Execute(&buf, scriptData{
		Config:      config,
		Commands:    commands,
		Save:        save,
		Delimiter:   delimiter,
		scriptFiles: files,
	}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
