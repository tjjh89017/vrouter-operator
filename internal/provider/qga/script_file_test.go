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
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// should give every dispatch its own script file in ScriptDir, so that two
// dispatches never write or run the same file.
func TestNewScriptPath_UniquePerDispatch(t *testing.T) {
	seen := make(map[string]bool)
	for range 100 {
		p, err := NewScriptPath()
		if err != nil {
			t.Fatalf("NewScriptPath: %v", err)
		}
		dir, name := path.Split(p)
		if dir != ScriptDir+"/" || !strings.HasPrefix(name, ScriptPrefix) || !strings.HasSuffix(name, ScriptSuffix) {
			t.Fatalf("path %q is not %s/%s<random>%s", p, ScriptDir, ScriptPrefix, ScriptSuffix)
		}
		if seen[p] {
			t.Fatalf("path %q returned twice", p)
		}
		seen[p] = true
	}
}

// frameStubs stand in for the router's script framework. Bash reads the file
// in BASH_ENV before the script, and a function takes precedence over a
// builtin of the same name, so the stubs replace source, configure, load,
// commit and save.
const frameStubs = `source() { :; }
configure() { :; }
load() { cat > "$OUT/loaded"; }
commit() { if [ -e "$SCRIPT" ]; then echo present; else echo absent; fi > "$OUT/script-at-commit"; }
save() { : > "$OUT/saved"; }
`

// fakeID prints FAKE_GROUP for "id -g -n", or a group other than vyattacfg.
const fakeID = `#!/bin/sh
[ "$1" = -g ] && [ "$2" = -n ] && echo "${FAKE_GROUP:-users}"
`

// fakeSG runs the inner command of "sg vyattacfg -c '/bin/vbash <file>'" with
// bash as the group vyattacfg.
const fakeSG = `#!/bin/sh
[ "$1" = vyattacfg ] && [ "$2" = -c ] || exit 99
: > "$OUT/sg-called"
FAKE_GROUP=vyattacfg exec bash ${3#/bin/vbash }
`

// should run the whole script after it removes its own file, also through the
// sg re-run that opens the file by path; and should remove stale script files,
// stale part files and the legacy fixed file, but leave fresh files of other
// dispatches and unrelated files alone.
func TestRenderScript_FrameRemovesOwnAndStaleFiles(t *testing.T) {
	requireTools(t, "bash")
	root := t.TempDir()
	scriptDir := filepath.Join(root, "root")
	legacyDir := filepath.Join(root, "tmp")
	bin := filepath.Join(root, "bin")
	out := filepath.Join(root, "out")
	for _, d := range []string{scriptDir, legacyDir, bin, out} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeFile := func(name, content string, mode os.FileMode, age time.Duration) string {
		t.Helper()
		if err := os.WriteFile(name, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		if age > 0 {
			old := time.Now().Add(-age)
			if err := os.Chtimes(name, old, old); err != nil {
				t.Fatal(err)
			}
		}
		return name
	}
	writeFile(filepath.Join(bin, "id"), fakeID, 0o700, 0)
	writeFile(filepath.Join(bin, "sg"), fakeSG, 0o700, 0)
	stubs := writeFile(filepath.Join(root, "stubs.sh"), frameStubs, 0o600, 0)

	legacy := filepath.Join(legacyDir, "vrouter-apply.sh")
	files := scriptFiles{
		LockPath:     filepath.Join(root, "apply.lock"),
		BusyExitCode: 75,
		ScriptDir:    scriptDir,
		ScriptGlob:   filepath.Join(scriptDir, ScriptPrefix+"*"+ScriptSuffix),
		PartGlob:     filepath.Join(scriptDir, ScriptPrefix+"*"+PartSuffix),
		LegacyDir:    legacyDir,
		LegacyPath:   legacy,
		StaleMinutes: 60,
	}
	// The config is far larger than any read buffer of the shell, so commit
	// runs only if the shell keeps reading the removed file.
	config := strings.Repeat("set system option x\n", 10000) + "set system host-name r1"
	script, err := renderScript(config, "", true, files)
	if err != nil {
		t.Fatalf("renderScript: %v", err)
	}

	own := writeFile(filepath.Join(scriptDir, ScriptPrefix+"own"+ScriptSuffix), string(script), 0o600, 0)
	stale := writeFile(filepath.Join(scriptDir, ScriptPrefix+"stale"+ScriptSuffix), "", 0o600, 2*time.Hour)
	fresh := writeFile(filepath.Join(scriptDir, ScriptPrefix+"fresh"+ScriptSuffix), "", 0o600, 30*time.Minute)
	stalePart := writeFile(filepath.Join(scriptDir, ScriptPrefix+"stale.0000"+PartSuffix), "", 0o600, 2*time.Hour)
	freshPart := writeFile(filepath.Join(scriptDir, ScriptPrefix+"fresh.0000"+PartSuffix), "", 0o600, 30*time.Minute)
	unrelated := writeFile(filepath.Join(scriptDir, "other.sh"), "", 0o600, 2*time.Hour)
	writeFile(legacy, "", 0o600, 2*time.Hour)
	unrelatedTmp := writeFile(filepath.Join(legacyDir, "vrouter-apply-x.sh"), "", 0o600, 2*time.Hour)

	cmd := exec.Command("bash", own)
	cmd.Env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"BASH_ENV="+stubs,
		"OUT="+out,
		"SCRIPT="+own,
		"FAKE_GROUP=",
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("script run failed: %v\n%s", err, output)
	}

	if _, err := os.Stat(filepath.Join(out, "sg-called")); err != nil {
		t.Errorf("the script did not re-run itself through sg: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(out, "script-at-commit")); err != nil || strings.TrimSpace(string(got)) != "absent" {
		t.Errorf("own script file at commit: %q, %v; want absent", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(out, "loaded")); err != nil || string(got) != config+"\n" {
		t.Errorf("load received %d bytes, %v; want the whole config of %d bytes", len(got), err, len(config)+1)
	}
	if _, err := os.Stat(filepath.Join(out, "saved")); err != nil {
		t.Errorf("save did not run: %v", err)
	}
	for _, p := range []string{own, stale, stalePart, legacy} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s still exists (err %v), want it removed", p, err)
		}
	}
	for _, p := range []string{fresh, freshPart, unrelated, unrelatedTmp} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s was removed (err %v), want it kept", p, err)
		}
	}
}
