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
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// startFrame runs the start command of a transfer in a temporary directory,
// with the guest tools linked into its own bin directory, which is the whole
// PATH of the start, and a fake vbash that records the script it runs.
type startFrame struct {
	t     *testing.T
	dir   string
	bin   string
	sh    string
	vbash string
	ran   string
	// pid is the process ID of the last start.
	pid int
}

// fakeVbash copies the script it runs to $RAN, writes its process ID to
// $RAN.pid and exits with $RC.
const fakeVbash = `#!/bin/sh
cat -- "$1" > "$RAN"
echo $$ > "$RAN.pid"
exit "${RC:-0}"
`

// guestTools are the tools that the start program runs.
var guestTools = []string{"sh", "cat", "gzip", "sha256sum", "rm"}

// newStartFrame returns a frame whose bin directory links each guest tool to
// the tool of this machine.
func newStartFrame(t *testing.T) *startFrame {
	t.Helper()
	requireTools(t, guestTools...)
	f := newEmptyFrame(t)
	for _, tool := range guestTools {
		p, _ := exec.LookPath(tool)
		f.link(tool, p)
	}
	f.sh = filepath.Join(f.bin, "sh")
	return f
}

// newBusyboxFrame returns a frame whose guest tools are the applets of
// busybox, as on a router image without coreutils. A missing busybox fails
// the test in CI and skips it elsewhere.
func newBusyboxFrame(t *testing.T) *startFrame {
	t.Helper()
	requireTools(t, "busybox")
	busybox, _ := exec.LookPath("busybox")
	f := newEmptyFrame(t)
	for _, tool := range guestTools {
		f.link(tool, busybox)
	}
	f.sh = filepath.Join(f.bin, "sh")
	return f
}

// newShellFrame returns a frame with the tools of this machine and shell,
// one of dash, bash and busybox, as the sh that runs the start program.
func newShellFrame(t *testing.T, shell string) *startFrame {
	t.Helper()
	requireTools(t, append([]string{shell}, guestTools[1:]...)...)
	f := newEmptyFrame(t)
	for _, tool := range guestTools[1:] {
		p, _ := exec.LookPath(tool)
		f.link(tool, p)
	}
	p, _ := exec.LookPath(shell)
	f.link("sh", p)
	f.sh = filepath.Join(f.bin, "sh")
	return f
}

// fakeTool replaces the guest tool with a program that prints output and
// exits 0.
func (f *startFrame) fakeTool(tool, output string) {
	f.t.Helper()
	f.removeTool(tool)
	program := "#!" + f.sh + "\ncat > /dev/null\nprintf '%s' '" + output + "'\n"
	if err := os.WriteFile(filepath.Join(f.bin, tool), []byte(program), 0o700); err != nil {
		f.t.Fatal(err)
	}
}

func newEmptyFrame(t *testing.T) *startFrame {
	dir := t.TempDir()
	f := &startFrame{t: t, dir: filepath.Join(dir, "root"), bin: filepath.Join(dir, "bin"),
		vbash: filepath.Join(dir, "vbash"), ran: filepath.Join(dir, "ran")}
	for _, d := range []string{f.dir, f.bin} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(f.vbash, []byte(fakeVbash), 0o700); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *startFrame) link(tool, target string) {
	if err := os.Symlink(target, filepath.Join(f.bin, tool)); err != nil {
		f.t.Fatal(err)
	}
}

// removeTool takes a guest tool away.
func (f *startFrame) removeTool(tool string) {
	if err := os.Remove(filepath.Join(f.bin, tool)); err != nil {
		f.t.Fatal(err)
	}
}

// transfer prepares script with its script file in the frame directory and
// writes the parts of at most chunk bytes. It returns the part paths.
func (f *startFrame) transfer(script []byte, chunk int) (*Transfer, []string) {
	f.t.Helper()
	tr, err := NewTransfer("test", script)
	if err != nil {
		f.t.Fatalf("NewTransfer: %v", err)
	}
	tr.ScriptPath = filepath.Join(f.dir, filepath.Base(tr.ScriptPath))
	chunks := tr.Chunks(chunk)
	parts := make([]string, 0, len(chunks))
	for i, c := range chunks {
		p := tr.PartPath(i)
		if err := os.WriteFile(p, c, 0o600); err != nil {
			f.t.Fatal(err)
		}
		parts = append(parts, p)
	}
	return tr, parts
}

// start runs the start command as the guest would and returns its exit code
// and stderr.
func (f *startFrame) start(tr *Transfer, parts []string, rc string) (int, string) {
	f.t.Helper()
	args := tr.StartArgs(parts)
	if args[0] != "/bin/sh" || args[1] != "-c" || args[2] != startShell(vbashPath) {
		f.t.Fatalf("start command = %q, want /bin/sh -c with the start program", args[:2])
	}
	args[2] = startShell(f.vbash)
	cmd := exec.Command(f.sh, args[1:]...)
	cmd.Env = []string{"PATH=" + f.bin, "RAN=" + f.ran, "RC=" + rc}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	f.pid = cmd.Process.Pid
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), stderr.String()
	}
	if err != nil {
		f.t.Fatalf("start: %v", err)
	}
	return 0, stderr.String()
}

func (f *startFrame) exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// files returns the names of the files left in the frame directory.
func (f *startFrame) files() []string {
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		f.t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// testScript returns a script of size bytes that compresses poorly, so that
// it needs several parts.
func testScript(size int) []byte {
	b := make([]byte, 0, size)
	for x := uint32(1); len(b) < size; {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		b = append(b, byte('a'+x%26))
	}
	return b
}

// should rebuild the whole script from several parts, run it, and leave no
// transfer file behind, with the tools of GNU coreutils and of busybox.
func TestStart_RunsScriptRebuiltFromParts(t *testing.T) {
	frames := map[string]func(*testing.T) *startFrame{"coreutils": newStartFrame, "busybox": newBusyboxFrame}
	for name, newFrame := range frames {
		t.Run(name, func(t *testing.T) {
			f := newFrame(t)
			script := testScript(200_000)
			tr, parts := f.transfer(script, 4096)
			if len(parts) < 10 {
				t.Fatalf("%d parts, want a script that needs many", len(parts))
			}
			if code, stderr := f.start(tr, parts, "0"); code != 0 {
				t.Fatalf("start exited %d, stderr %q; want 0", code, stderr)
			}
			ran, err := os.ReadFile(f.ran)
			if err != nil || !bytes.Equal(ran, script) {
				t.Fatalf("the run got %d bytes (err %v), want the script of %d bytes", len(ran), err, len(script))
			}
			// The fake vbash does not remove the script as the real script
			// does, so only the script file stays.
			if files := f.files(); !slices.Equal(files, []string{filepath.Base(tr.ScriptPath)}) {
				t.Errorf("files after the start: %q, want only the script file", files)
			}
		})
	}
}

// should keep the exit code of the apply script, so the guest lock code
// still reaches the provider.
func TestStart_KeepsExitCodeOfScript(t *testing.T) {
	f := newStartFrame(t)
	tr, parts := f.transfer([]byte("echo hi\n"), 4096)
	if code, _ := f.start(tr, parts, "75"); code != 75 {
		t.Fatalf("start exited %d, want the 75 of the script", code)
	}
}

// should run the script in the process that the guest agent started, so
// that the process ID the provider polls is the one of the apply script.
func TestStart_RunsScriptInStartedProcess(t *testing.T) {
	f := newStartFrame(t)
	// Parts of 8 bytes, so the start joins many parts.
	tr, parts := f.transfer([]byte("echo hi\n"), 8)
	if code, stderr := f.start(tr, parts, "0"); code != 0 {
		t.Fatalf("start exited %d, stderr %q; want 0", code, stderr)
	}
	pid, err := os.ReadFile(f.ran + ".pid")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(pid)); got != strconv.Itoa(f.pid) {
		t.Fatalf("the script ran as process %s, want the started process %d", got, f.pid)
	}
}

// should neither run nor keep a script that did not arrive whole, and say
// why with the marker of the case: the rebuild marker when the parts cannot
// be joined or decompressed or a tool is missing, the mismatch marker when
// the rebuilt script has another sha256. Data that gzip may or may not
// reject (parts out of order, a part repeated) gives one of the two.
func TestStart_FailedTransferRunsNothingAndSaysWhy(t *testing.T) {
	const either = "either"
	rebuild, mismatch := providertypes.TransferRebuildFailedMarker, providertypes.TransferMismatchMarker
	cases := map[string]struct {
		frame  func(*testing.T) *startFrame
		change func(t *testing.T, f *startFrame, tr *Transfer, parts []string) []string
		marker string
	}{
		"wrong sum": {newStartFrame, func(_ *testing.T, _ *startFrame, tr *Transfer, parts []string) []string {
			tr.Sum = strings.Repeat("0", 64)
			return parts
		}, mismatch},
		"wrong sum on busybox": {newBusyboxFrame, func(_ *testing.T, _ *startFrame, tr *Transfer, parts []string) []string {
			tr.Sum = strings.Repeat("0", 64)
			return parts
		}, mismatch},
		"part of another dispatch": {newStartFrame, func(t *testing.T, f *startFrame, tr *Transfer, parts []string) []string {
			other, err := NewTransfer("test", []byte("echo other\n"))
			if err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(f.dir, filepath.Base(other.PartPath(0)))
			if err := os.WriteFile(p, other.Data, 0o600); err != nil {
				t.Fatal(err)
			}
			return append(slices.Clone(parts), p)
		}, mismatch},
		"last part lost": {newStartFrame, func(t *testing.T, _ *startFrame, _ *Transfer, parts []string) []string {
			if err := os.Remove(parts[len(parts)-1]); err != nil {
				t.Fatal(err)
			}
			return parts[:len(parts)-1]
		}, rebuild},
		"part file missing": {newStartFrame, func(t *testing.T, _ *startFrame, _ *Transfer, parts []string) []string {
			if err := os.Remove(parts[1]); err != nil {
				t.Fatal(err)
			}
			return parts
		}, rebuild},
		"gzip missing": {newStartFrame, func(_ *testing.T, f *startFrame, _ *Transfer, parts []string) []string {
			f.removeTool("gzip")
			return parts
		}, rebuild},
		"sha256sum missing": {newStartFrame, func(_ *testing.T, f *startFrame, _ *Transfer, parts []string) []string {
			f.removeTool("sha256sum")
			return parts
		}, rebuild},
		"parts out of order": {newStartFrame, func(_ *testing.T, _ *startFrame, _ *Transfer, parts []string) []string {
			swapped := slices.Clone(parts)
			swapped[0], swapped[1] = swapped[1], swapped[0]
			return swapped
		}, either},
		"part written twice": {newStartFrame, func(t *testing.T, _ *startFrame, _ *Transfer, parts []string) []string {
			// The data of the first part twice: one of its writes repeated.
			data, err := os.ReadFile(parts[0])
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(parts[0], append(data, data...), 0o600); err != nil {
				t.Fatal(err)
			}
			return parts
		}, either},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := tc.frame(t)
			tr, parts := f.transfer(testScript(20_000), 4096)
			started := tc.change(t, f, tr, parts)
			code, stderr := f.start(tr, started, "0")
			st := providertypes.ExecStatus{Exited: true, ExitCode: code, Stderr: stderr}
			_, isTransfer := st.TransferFailure()
			hasRebuild, hasMismatch := hasLine(stderr, rebuild), hasLine(stderr, mismatch)
			ok := (tc.marker == rebuild && hasRebuild && !hasMismatch) ||
				(tc.marker == mismatch && hasMismatch && !hasRebuild) ||
				(tc.marker == either && hasRebuild != hasMismatch)
			if code != providertypes.TransferFailedExitCode || !ok || !isTransfer {
				t.Fatalf("start exited %d, stderr %q; want %d with the marker %q",
					code, stderr, providertypes.TransferFailedExitCode, tc.marker)
			}
			if f.exists(f.ran) {
				t.Error("the script ran")
			}
			if files := f.files(); len(files) != 0 {
				t.Errorf("files after the failed start: %q, want none", files)
			}
		})
	}
}

// should neither run nor keep the script when sha256sum prints nothing or a
// cut sum, and say so with the mismatch marker, under dash, bash and the sh
// of busybox. The sum that the start compares with is cut the same way, so
// only the length check of the computed sum keeps the two from matching.
func TestStart_EmptyOrCutSumIsMismatch(t *testing.T) {
	// The output of the fake sha256sum, and the sum the start compares with.
	sums := map[string][2]string{"prints nothing": {"", ""}, "prints a cut sum": {"0123abcd  -", "0123abcd"}}
	for _, shell := range []string{"dash", "bash", "busybox"} {
		for name, sum := range sums {
			t.Run(shell+"/"+name, func(t *testing.T) {
				f := newShellFrame(t, shell)
				f.fakeTool("sha256sum", sum[0])
				tr, parts := f.transfer([]byte("echo hi\n"), 4096)
				tr.Sum = sum[1]
				code, stderr := f.start(tr, parts, "0")
				st := providertypes.ExecStatus{Exited: true, ExitCode: code, Stderr: stderr}
				if why, ok := st.TransferFailure(); !ok || !hasLine(stderr, providertypes.TransferMismatchMarker) {
					t.Fatalf("start exited %d (%q, %v), stderr %q; want exit %d with the mismatch marker",
						code, why, ok, stderr, providertypes.TransferFailedExitCode)
				}
				if f.exists(f.ran) {
					t.Error("the script ran")
				}
				if files := f.files(); len(files) != 0 {
					t.Errorf("files after the start: %q, want none", files)
				}
			})
		}
	}
}

// should report a script file that cannot be written, as on a full disk or
// a directory that is not writable, with the rebuild marker and the message
// of the tool.
func TestStart_UnwritableScriptSaysRebuildFailed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a directory without write permission")
	}
	f := newStartFrame(t)
	tr, parts := f.transfer(testScript(20_000), 4096)
	// The parts stay readable; only the script file cannot be created.
	tr.ScriptPath = filepath.Join(f.dir, "ro", filepath.Base(tr.ScriptPath))
	if err := os.Mkdir(filepath.Dir(tr.ScriptPath), 0o500); err != nil {
		t.Fatal(err)
	}
	code, stderr := f.start(tr, parts, "0")
	if code != providertypes.TransferFailedExitCode || !hasLine(stderr, providertypes.TransferRebuildFailedMarker) ||
		!strings.Contains(stderr, "Permission denied") {
		t.Fatalf("start exited %d, stderr %q; want %d with the tool error and the rebuild marker",
			code, stderr, providertypes.TransferFailedExitCode)
	}
	if f.exists(f.ran) {
		t.Error("the script ran")
	}
}

// hasLine reports whether text has a line equal to line.
func hasLine(text, line string) bool {
	for l := range strings.Lines(text) {
		if strings.TrimSuffix(l, "\n") == line {
			return true
		}
	}
	return false
}

// should compress the script and give the sha256 of the uncompressed script.
func TestNewTransfer_CompressesAndSums(t *testing.T) {
	script := []byte(strings.Repeat("set firewall group network-group G network 10.0.0.0/24\n", 1000))
	tr, err := NewTransfer("test", script)
	if err != nil {
		t.Fatalf("NewTransfer: %v", err)
	}
	if len(tr.Sum) != 64 {
		t.Errorf("sum %q is not a hex sha256", tr.Sum)
	}
	zr, err := gzip.NewReader(bytes.NewReader(tr.Data))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(zr)
	if err != nil || !bytes.Equal(got, script) {
		t.Fatalf("data decompresses to %d bytes (err %v), want the script", len(got), err)
	}
	if len(tr.Data) >= len(script)/10 {
		t.Errorf("data is %d bytes for a repetitive script of %d bytes, want it compressed", len(tr.Data), len(script))
	}
}

// should accept a script of exactly MaxScriptBytes and refuse one byte more
// with the size and the limit.
func TestNewTransfer_SizeLimit(t *testing.T) {
	if _, err := NewTransfer("KubeVirt", make([]byte, MaxScriptBytes)); err != nil {
		t.Fatalf("NewTransfer at the limit: %v", err)
	}
	_, err := NewTransfer("KubeVirt", make([]byte, MaxScriptBytes+1))
	var tooLarge *providertypes.ScriptTooLargeError
	if !errors.Is(err, providertypes.ErrScriptTooLarge) || !errors.As(err, &tooLarge) {
		t.Fatalf("NewTransfer above the limit: %v, want ErrScriptTooLarge", err)
	}
	if tooLarge.Size != MaxScriptBytes+1 || tooLarge.Limit != MaxScriptBytes || tooLarge.Provider != "KubeVirt" {
		t.Errorf("error = %+v, want size %d and limit %d", tooLarge, MaxScriptBytes+1, MaxScriptBytes)
	}
}

// should split the data into chunks of the given size in order, and name
// parts so that they sort in part order and match the stale-file sweep.
func TestTransfer_ChunksAndPartNames(t *testing.T) {
	tr := &Transfer{ScriptPath: "/root/vrouter-apply-ab.sh", Data: testScript(10_001)}
	chunks := tr.Chunks(1000)
	if len(chunks) != 11 || len(chunks[10]) != 1 || !bytes.Equal(bytes.Join(chunks, nil), tr.Data) {
		t.Fatalf("chunks: %d, last %d bytes; want 11 that join to the data", len(chunks), len(chunks[len(chunks)-1]))
	}
	names := []string{tr.PartPath(10), tr.PartPath(2), tr.PartPath(0)}
	slices.Sort(names)
	want := []string{"/root/vrouter-apply-ab.0000.part", "/root/vrouter-apply-ab.0002.part", "/root/vrouter-apply-ab.0010.part"}
	if !slices.Equal(names, want) {
		t.Errorf("sorted part names = %q, want %q", names, want)
	}
	for _, p := range want {
		if ok, _ := filepath.Match(guestScriptFiles.PartGlob, p); !ok {
			t.Errorf("part %s does not match the sweep pattern %s", p, guestScriptFiles.PartGlob)
		}
	}
}

// should give a guest-exec command that the guest agent parses back to the
// same program and arguments.
func TestGuestExec_RoundTrip(t *testing.T) {
	argv := []string{"/bin/sh", "-c", startShell(vbashPath), "sh", "/root/a.sh", "<&>"}
	var cmd struct {
		Execute   string `json:"execute"`
		Arguments struct {
			Path          string   `json:"path"`
			Arg           []string `json:"arg"`
			CaptureOutput bool     `json:"capture-output"`
		} `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(GuestExec(argv, true)), &cmd); err != nil {
		t.Fatal(err)
	}
	if cmd.Execute != "guest-exec" || cmd.Arguments.Path != argv[0] || !slices.Equal(cmd.Arguments.Arg, argv[1:]) ||
		!cmd.Arguments.CaptureOutput {
		t.Errorf("command = %+v, want guest-exec of %q", cmd, argv)
	}
}

// should say that the transfer ended and keep the cause, also when the
// transport reported the end only as an I/O timeout, and keep an error of a
// transfer that did not end as it is.
func TestTransferError_NamesTheEnd(t *testing.T) {
	ioTimeout := errors.New("read tcp: i/o timeout")
	if err := TransferError(t.Context(), ioTimeout); err != ioTimeout { //nolint:errorlint // same value expected
		t.Fatalf("TransferError of a live transfer = %v, want the error as it is", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Nanosecond)
	defer cancel()
	<-ctx.Done()
	err := TransferError(ctx, ioTimeout)
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ioTimeout) ||
		!strings.Contains(err.Error(), "apply transfer ended") {
		t.Fatalf("TransferError = %v, want the end of the transfer and the I/O error", err)
	}
}

// should give the removal after a failed transfer a context that does not
// end with the context of the transfer, and that ends after CleanupTimeout.
func TestCleanupContext_OutlivesCallerAndEnds(t *testing.T) {
	parent, cancelParent := context.WithCancel(t.Context())
	cancelParent()
	before := time.Now()
	ctx, cancel := CleanupContext(parent)
	defer cancel()
	if err := ctx.Err(); err != nil {
		t.Fatalf("cleanup context ended with its parent: %v", err)
	}
	deadline, ok := ctx.Deadline()
	if !ok || deadline.Before(before.Add(CleanupTimeout)) || deadline.After(time.Now().Add(CleanupTimeout)) {
		t.Fatalf("cleanup deadline = %v (set %v), want %s from now", deadline, ok, CleanupTimeout)
	}
}
