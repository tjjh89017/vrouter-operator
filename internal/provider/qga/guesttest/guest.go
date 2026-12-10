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

// Package guesttest is a fake router for provider tests: a file system for
// the files that the guest agent writes, and the guest commands that the
// apply transfer runs. It runs the start program of the transfer with a real
// shell, so a provider test checks the script that the start would run.
package guesttest

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// Result is the exit status of a guest command.
type Result struct {
	ExitCode int
	Stderr   string
}

// Guest holds the files of the fake router and the commands it ran.
type Guest struct {
	t       *testing.T
	mu      sync.Mutex
	files   map[string][]byte
	ran     map[int64][]byte
	results map[int64]Result
	execs   [][]string
	nextPID int64
}

// New returns an empty guest. It skips the test, or fails it in CI, when a
// tool of the start program is missing.
func New(t *testing.T) *Guest {
	t.Helper()
	for _, tool := range []string{"sh", "cat", "gzip", "sha256sum", "rm"} {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("CI") == "true" {
				t.Fatalf("%s not available in CI: %v", tool, err)
			}
			t.Skipf("%s not available in test environment", tool)
		}
	}
	return &Guest{t: t, files: make(map[string][]byte), ran: make(map[int64][]byte),
		results: make(map[int64]Result), nextPID: 100}
}

// Create creates or truncates the file p.
func (g *Guest) Create(p string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.files[p] = nil
}

// Append appends data to the file p.
func (g *Guest) Append(p string, data []byte) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.files[p] = append(g.files[p], data...)
}

// Files returns the paths of the files that exist, sorted.
func (g *Guest) Files() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	paths := make([]string, 0, len(g.files))
	for p := range g.files {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	return paths
}

// Execs returns the command lines that Exec ran, in order.
func (g *Guest) Execs() [][]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.execs)
}

// Ran returns the scripts that vbash ran, by process ID.
func (g *Guest) Ran() map[int64][]byte {
	g.mu.Lock()
	defer g.mu.Unlock()
	ran := make(map[int64][]byte, len(g.ran))
	for pid, s := range g.ran {
		ran[pid] = s
	}
	return ran
}

// Result returns the exit status of the command with process ID pid.
func (g *Guest) Result(pid int64) (Result, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r, ok := g.results[pid]
	return r, ok
}

// Exec runs a guest command and returns its process ID. It knows rm -f of
// files, vbash of a script file, and the start program of the apply
// transfer; another command fails the test.
func (g *Guest) Exec(argv []string) int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.execs = append(g.execs, slices.Clone(argv))
	g.nextPID++
	pid := g.nextPID
	switch {
	case len(argv) >= 4 && argv[0] == "/bin/rm" && argv[1] == "-f" && argv[2] == "--":
		for _, p := range argv[3:] {
			delete(g.files, p)
		}
		g.results[pid] = Result{}
	case len(argv) == 2 && argv[0] == "/bin/vbash":
		// The real apply script removes its own file when it runs.
		if data, ok := g.files[argv[1]]; ok {
			g.ran[pid] = data
			delete(g.files, argv[1])
			g.results[pid] = Result{}
		} else {
			g.results[pid] = Result{ExitCode: 127, Stderr: "/bin/vbash: " + argv[1] + ": No such file or directory"}
		}
	case len(argv) >= 6 && argv[0] == "/bin/sh" && argv[1] == "-c" && argv[3] == "sh":
		g.results[pid] = g.start(pid, argv)
	default:
		g.t.Errorf("unexpected guest command %q", argv)
		g.results[pid] = Result{ExitCode: 127}
	}
	return pid
}

// fakeVbash copies the script it runs to $RAN.
const fakeVbash = "#!/bin/sh\ncat -- \"$1\" > \"$RAN\"\n"

// start runs the start program with sh in a temporary directory that holds
// the guest files it names, and copies the outcome back. The fake vbash takes
// the place of /bin/vbash; the real apply script removes its own file when it
// runs, so a script that ran leaves no file.
func (g *Guest) start(pid int64, argv []string) Result {
	dir := g.t.TempDir()
	local := func(p string) string { return filepath.Join(dir, path.Base(p)) }
	vbash := filepath.Join(dir, "vbash")
	ranFile := filepath.Join(dir, "ran")
	if err := os.WriteFile(vbash, []byte(fakeVbash), 0o700); err != nil {
		g.t.Fatal(err)
	}
	program := strings.Replace(argv[2], "exec /bin/vbash ", "exec "+vbash+" ", 1)
	if program == argv[2] {
		g.t.Errorf("start program does not run /bin/vbash:\n%s", argv[2])
	}
	args := make([]string, 0, len(argv))
	args = append(args, "-c", program, "sh", local(argv[4]), argv[5])
	for _, p := range argv[6:] {
		if data, ok := g.files[p]; ok {
			if err := os.WriteFile(local(p), data, 0o600); err != nil {
				g.t.Fatal(err)
			}
		}
		args = append(args, local(p))
	}
	cmd := exec.Command("sh", args...)
	cmd.Env = append(os.Environ(), "RAN="+ranFile)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	res := Result{}
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			g.t.Fatalf("start program: %v", err)
		}
		res.ExitCode = exitErr.ExitCode()
	}
	res.Stderr = stderr.String()
	for _, p := range append([]string{argv[4]}, argv[6:]...) {
		if data, err := os.ReadFile(local(p)); err == nil {
			g.files[p] = data
		} else {
			delete(g.files, p)
		}
	}
	if ran, err := os.ReadFile(ranFile); err == nil {
		g.ran[pid] = ran
		delete(g.files, argv[4])
	}
	return res
}

// String describes the files, for a test failure.
func (g *Guest) String() string {
	return fmt.Sprintf("files %q", g.Files())
}
