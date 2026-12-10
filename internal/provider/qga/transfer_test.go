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

// startFrame runs the start command of a transfer with sh, in a temporary
// directory, with a fake vbash that records the script it runs.
type startFrame struct {
	t     *testing.T
	dir   string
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

func newStartFrame(t *testing.T) *startFrame {
	t.Helper()
	requireTools(t, "sh", "cat", "gzip", "sha256sum", "rm")
	dir := t.TempDir()
	f := &startFrame{t: t, dir: dir, vbash: filepath.Join(dir, "vbash"), ran: filepath.Join(dir, "ran")}
	if err := os.WriteFile(f.vbash, []byte(fakeVbash), 0o700); err != nil {
		t.Fatal(err)
	}
	return f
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
	cmd := exec.Command("sh", args[1:]...)
	cmd.Env = append(os.Environ(), "RAN="+f.ran, "RC="+rc)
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
// part file behind.
func TestStart_RunsScriptRebuiltFromParts(t *testing.T) {
	f := newStartFrame(t)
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
	for _, p := range parts {
		if f.exists(p) {
			t.Errorf("part %s still exists", p)
		}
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
	// Parts of 8 bytes: the process ID stays the same across many parts.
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

// should neither run a script that does not match its sha256 nor keep it:
// a wrong sum, a missing part, a part written twice, parts in the wrong
// order and a part of another dispatch all fail.
func TestStart_MismatchRunsNothingAndRemovesScript(t *testing.T) {
	cases := map[string]func(tr *Transfer, parts []string) []string{
		"wrong sum": func(tr *Transfer, parts []string) []string {
			tr.Sum = strings.Repeat("0", 64)
			return parts
		},
		"missing part": func(_ *Transfer, parts []string) []string {
			return parts[:len(parts)-1]
		},
		"parts out of order": func(_ *Transfer, parts []string) []string {
			swapped := slices.Clone(parts)
			swapped[0], swapped[1] = swapped[1], swapped[0]
			return swapped
		},
		"part written twice": func(_ *Transfer, parts []string) []string {
			// The data of the first part twice: one of its writes repeated.
			data, err := os.ReadFile(parts[0])
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(parts[0], append(data, data...), 0o600); err != nil {
				t.Fatal(err)
			}
			return parts
		},
		"part of another dispatch": func(tr *Transfer, parts []string) []string {
			other, err := NewTransfer("test", []byte("echo other\n"))
			if err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(filepath.Dir(tr.ScriptPath), filepath.Base(other.PartPath(0)))
			if err := os.WriteFile(p, other.Data, 0o600); err != nil {
				t.Fatal(err)
			}
			return append(slices.Clone(parts), p)
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			f := newStartFrame(t)
			tr, parts := f.transfer(testScript(20_000), 4096)
			started := change(tr, parts)
			code, stderr := f.start(tr, started, "0")
			if code != ScriptMismatchExitCode || !strings.Contains(stderr, ScriptMismatchMessage) {
				t.Fatalf("start exited %d, stderr %q; want %d with the mismatch message",
					code, stderr, ScriptMismatchExitCode)
			}
			if f.exists(f.ran) {
				t.Error("the script ran")
			}
			if f.exists(tr.ScriptPath) {
				t.Error("the script file still exists")
			}
			for _, p := range started {
				if f.exists(p) {
					t.Errorf("part %s still exists", p)
				}
			}
		})
	}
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
