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
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// lockFrame runs rendered apply scripts with bash, the fake id and sg of the
// frame test, the real flock, and stubs for the router's script framework.
type lockFrame struct {
	t         *testing.T
	root      string
	bin       string
	out       string
	scriptDir string
	stubs     string
	files     scriptFiles
}

func newLockFrame(t *testing.T, stubs string) *lockFrame {
	t.Helper()
	for _, tool := range []string{"bash", "flock"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available in test environment", tool)
		}
	}
	root := t.TempDir()
	f := &lockFrame{
		t: t, root: root,
		bin: filepath.Join(root, "bin"), out: filepath.Join(root, "out"),
		scriptDir: filepath.Join(root, "root"),
	}
	for _, d := range []string{f.bin, f.out, f.scriptDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f.write(filepath.Join(f.bin, "id"), fakeID, 0o700)
	f.write(filepath.Join(f.bin, "sg"), fakeSG, 0o700)
	f.stubs = filepath.Join(root, "stubs.sh")
	f.write(f.stubs, stubs, 0o600)
	f.files = scriptFiles{
		LockPath:     filepath.Join(root, "apply.lock"),
		BusyExitCode: providertypes.ApplyBusyExitCode,
		ScriptDir:    f.scriptDir,
		ScriptGlob:   filepath.Join(f.scriptDir, ScriptPrefix+"*"+ScriptSuffix),
		LegacyDir:    filepath.Join(root, "tmp"),
		LegacyPath:   filepath.Join(root, "tmp", "vrouter-apply.sh"),
		StaleMinutes: 60,
	}
	return f
}

func (f *lockFrame) write(name, content string, mode os.FileMode) {
	f.t.Helper()
	if err := os.WriteFile(name, []byte(content), mode); err != nil {
		f.t.Fatal(err)
	}
}

// run renders an apply script with commands, writes it as name, runs it, and
// returns its exit code and the path of its file.
func (f *lockFrame) run(name, commands string) (int, string) {
	f.t.Helper()
	script, err := renderScript("set system host-name r1", commands, true, f.files)
	if err != nil {
		f.t.Fatalf("renderScript: %v", err)
	}
	own := filepath.Join(f.scriptDir, ScriptPrefix+name+ScriptSuffix)
	f.write(own, string(script), 0o600)
	cmd := exec.Command("bash", own)
	cmd.Env = append(os.Environ(),
		"PATH="+f.bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"BASH_ENV="+f.stubs,
		"OUT="+f.out,
		"SCRIPT="+own,
		"LOCK="+f.files.LockPath,
		"FAKE_GROUP=",
	)
	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return 0, own
	case errors.As(err, &exitErr):
		f.t.Logf("script %s exited %d: %s", name, exitErr.ExitCode(), output)
		return exitErr.ExitCode(), own
	default:
		f.t.Fatalf("run script %s: %v", name, err)
		return -1, own
	}
}

func (f *lockFrame) exists(name string) bool {
	_, err := os.Lstat(filepath.Join(f.out, name))
	return err == nil
}

// tryLock takes the guest lock without waiting and reports whether it got
// it. A lock it got is released when the test ends.
func (f *lockFrame) tryLock() bool {
	f.t.Helper()
	file, err := os.OpenFile(f.files.LockPath, os.O_RDONLY|os.O_CREATE, 0o600)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = file.Close() })
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return false
		}
		f.t.Fatal(err)
	}
	return true
}

const loadStubs = `source() { :; }
configure() { :; }
load() { cat > "$OUT/loaded"; }
commit() { :; }
save() { :; }
`

// should exit with the busy exit code before it loads anything when another
// apply run holds the guest lock, and still remove its own script file.
func TestRenderScript_BusyRunExitsBeforeLoadAndRemovesItsFile(t *testing.T) {
	f := newLockFrame(t, loadStubs)
	if !f.tryLock() {
		t.Fatal("could not take the free lock")
	}

	code, own := f.run("busy", "")
	if code != providertypes.ApplyBusyExitCode {
		t.Fatalf("exit code = %d, want %d", code, providertypes.ApplyBusyExitCode)
	}
	if f.exists("sg-called") || f.exists("loaded") {
		t.Fatal("the busy run re-ran itself or loaded the configuration")
	}
	if _, err := os.Lstat(own); !os.IsNotExist(err) {
		t.Fatalf("own script file still exists (err %v), want it removed", err)
	}
}

// should hold the guest lock during the apply, and create the lock file so
// that no other user can open it.
func TestRenderScript_HoldsPrivateLockDuringApply(t *testing.T) {
	f := newLockFrame(t, `source() { :; }
configure() { :; }
load() { cat > /dev/null; }
commit() { if flock -n "$LOCK" true; then echo free; else echo held; fi > "$OUT/lock-at-commit"; }
save() { :; }
`)
	if code, _ := f.run("one", ""); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	got, err := os.ReadFile(filepath.Join(f.out, "lock-at-commit"))
	if err != nil || strings.TrimSpace(string(got)) != "held" {
		t.Fatalf("lock at commit = %q, %v; want held", got, err)
	}
	info, err := os.Stat(f.files.LockPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		t.Fatalf("lock file mode = %v, want no access for group and others", perm)
	}
	if !f.tryLock() {
		t.Fatal("the lock is still held after the run ended")
	}
}

// should release the guest lock when the apply ends, even when the commit
// started a process that outlives the run: a service that the commit starts
// must not keep every later apply busy.
func TestRenderScript_LongLivedChildDoesNotKeepLock(t *testing.T) {
	f := newLockFrame(t, `source() { :; }
configure() { :; }
load() { cat > "$OUT/loaded"; }
commit() { sleep 60 </dev/null >/dev/null 2>&1 & echo $! > "$OUT/child"; }
save() { :; }
`)
	code, _ := f.run("one", "")
	raw, err := os.ReadFile(filepath.Join(f.out, "child"))
	if err != nil {
		t.Fatalf("the commit stub started no child: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("the child of the commit is gone (%v), want it alive", err)
	}

	if err := os.Remove(filepath.Join(f.out, "loaded")); err != nil {
		t.Fatal(err)
	}
	if code, _ := f.run("two", ""); code != 0 || !f.exists("loaded") {
		t.Fatalf("second apply = exit code %d, loaded %v; want 0, true (the child holds the lock)", code, f.exists("loaded"))
	}
}

// should not exit with the busy exit code when the commands section exits
// with it, so that the controller does not take a finished apply for a
// busy router.
func TestRenderScript_CommandsCannotExitWithBusyCode(t *testing.T) {
	f := newLockFrame(t, loadStubs)
	code, _ := f.run("one", "exit "+strconv.Itoa(providertypes.ApplyBusyExitCode))
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if !f.exists("loaded") {
		t.Fatal("the configuration was not loaded")
	}
}

// aliasStubs define the config commands the way the router's script
// framework does: as aliases that sourcing the framework creates. Bash
// expands an alias only in a command that it parses after the alias exists.
const aliasStubs = `_load() { cat > "$OUT/loaded"; }
_commit() { : > "$OUT/committed"; }
source() { shopt -s expand_aliases; alias configure=: load=_load commit=_commit save=:; }
`

// should run configure, load and commit when the framework defines them as
// aliases: the script must not parse them before it sources the framework,
// for example inside a compound command that starts before the source.
func TestRenderScript_RunsFrameworkAliases(t *testing.T) {
	f := newLockFrame(t, aliasStubs)
	if code, _ := f.run("one", ""); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if !f.exists("loaded") || !f.exists("committed") {
		t.Fatalf("loaded %v, committed %v; want both", f.exists("loaded"), f.exists("committed"))
	}
}
