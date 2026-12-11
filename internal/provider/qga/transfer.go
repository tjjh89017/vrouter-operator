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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// A provider sends the apply script to the router as a transfer: the script
// is gzip-compressed and written in one or more part files next to the script
// file. One guest command, StartArgs, then rebuilds the script from the parts,
// checks its sha256 and runs it. A guest agent call carries a bounded amount
// of data, so a large script needs several calls; the check makes sure that a
// script the calls did not deliver whole never runs.

// MaxScriptBytes is the largest rendered apply script that the providers
// which write the script through the guest agent accept. The transfer itself
// carries more, but the router must commit the configuration within the
// apply timeout of 5 minutes, and its commit time grows faster than the
// size: on a 2-vCPU KVM guest a configuration of 200 KB of firewall network
// groups or rules took 150 to 160 seconds, and one of 500 KB took 300 to 350
// seconds.
const MaxScriptBytes = 256 << 10

// TransferTimeout bounds the guest calls of one transfer, from the first
// write to the start. A provider transfers inside the reconcile, and the
// VRouterConfig controller has one reconcile worker, so a slow path to the
// guest must not hold every other router for long. The slowest expected
// transfer, a script at MaxScriptBytes that does not compress on a remote
// cluster, takes 68 pod execs, about 10 seconds at 0.15 seconds each. The
// bound also keeps a transfer far shorter than StaleScriptMinutes, so the
// stale-file sweep of another run never removes a part file that a transfer
// still writes.
const TransferTimeout = 60 * time.Second

// CleanupTimeout bounds the removal of the files of a transfer that failed.
// The removal runs after the transfer ended, also when TransferTimeout ended
// it.
const CleanupTimeout = 10 * time.Second

// CleanupContext returns the context for the removal after a failed
// transfer: it does not end with ctx, which may have passed its deadline,
// and ends after CleanupTimeout.
func CleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), CleanupTimeout)
}

// TransferError returns err of a guest call of the transfer whose context
// is ctx. When ctx has ended, it says so and wraps the cause as well: the
// transport may report the end of ctx only as an I/O timeout.
func TransferError(ctx context.Context, err error) error {
	if ctx.Err() == nil {
		return err
	}
	return fmt.Errorf("apply transfer ended: %w: %w", context.Cause(ctx), err)
}

// PartSuffix ends the name of a part file of a transfer. The stale-file sweep
// of the apply script removes part files that no start removed.
const PartSuffix = ".part"

// vbashPath is the shell that runs the apply script on the router.
const vbashPath = "/bin/vbash"

// startShell returns the fixed shell program that StartArgs runs. Its
// arguments are the script path, the sha256 of the script and the part paths
// in order.
//
// It joins the parts into one compressed file, decompresses that into the
// script file and computes the sha256 of the script. Each step is checked on
// its own, because sh has no pipefail: when one fails (a part is missing, the
// data is not gzip, the disk is full, a tool is missing) it removes every
// file and exits with TransferFailedExitCode and the rebuild marker. Only the
// comparison of the sums gates the run: on a mismatch it removes every file
// and exits with the mismatch marker. A computed sum that is not 64
// characters long counts as a mismatch, so an empty or cut output of
// sha256sum never matches. sha256sum reads standard input and
// prints "<sum>  -" on GNU coreutils and on busybox alike; busybox has no
// --status for -c. exec keeps the process ID that the provider polls, so its
// exit status is the exit status of the apply script. The program has no
// data from the configuration in it.
func startShell(vbash string) string {
	return `f=$1; sum=$2; shift 2
z=${f%` + ScriptSuffix + `}.gz` + PartSuffix + `
if cat -- "$@" > "$z" && gzip -dc < "$z" > "$f" && got=$(sha256sum < "$f"); then
  rm -f -- "$z" "$@"
  got=${got%% *}
  if [ ${#got} -eq 64 ] && [ "$got" = "$sum" ]; then
    exec ` + vbash + ` "$f"
  fi
  rm -f -- "$f"
  echo '` + providertypes.TransferMismatchMarker + `' >&2
  exit ` + fmt.Sprint(providertypes.TransferFailedExitCode) + `
fi
rm -f -- "$z" "$f" "$@"
echo '` + providertypes.TransferRebuildFailedMarker + `' >&2
exit ` + fmt.Sprint(providertypes.TransferFailedExitCode) + `
`
}

// Transfer is the apply script of one dispatch, prepared for the guest.
type Transfer struct {
	// ScriptPath is the guest file that the start rebuilds and runs.
	ScriptPath string
	// Sum is the hex sha256 of the script.
	Sum string
	// Data is the gzip-compressed script, the content of the part files.
	Data []byte
}

// NewTransfer prepares script for a new script file of its own. It returns
// a *ScriptTooLargeError for provider when the script passes MaxScriptBytes,
// before any guest call.
func NewTransfer(provider string, script []byte) (*Transfer, error) {
	if len(script) > MaxScriptBytes {
		return nil, &providertypes.ScriptTooLargeError{
			Provider: provider,
			Payload:  "rendered apply script",
			Reason:   "size limit of an apply script that the guest agent transfers",
			Size:     len(script),
			Limit:    MaxScriptBytes,
			Unit:     "bytes",
		}
	}
	scriptPath, err := NewScriptPath()
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(script); err != nil {
		return nil, fmt.Errorf("compress apply script: %w", err)
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("compress apply script: %w", err)
	}
	sum := sha256.Sum256(script)
	return &Transfer{ScriptPath: scriptPath, Sum: hex.EncodeToString(sum[:]), Data: buf.Bytes()}, nil
}

// PartPath returns the guest path of part i. Part names sort in part order.
func (t *Transfer) PartPath(i int) string {
	return strings.TrimSuffix(t.ScriptPath, ScriptSuffix) + fmt.Sprintf(".%04d", i) + PartSuffix
}

// Chunks splits Data into pieces of at most size bytes, in order.
func (t *Transfer) Chunks(size int) [][]byte {
	chunks := make([][]byte, 0, (len(t.Data)+size-1)/size)
	for off := 0; off < len(t.Data); off += size {
		chunks = append(chunks, t.Data[off:min(off+size, len(t.Data))])
	}
	return chunks
}

// StartArgs returns the guest command, program and arguments, that rebuilds
// the script from the parts, checks it and runs it.
func (t *Transfer) StartArgs(parts []string) []string {
	return append([]string{"/bin/sh", "-c", startShell(vbashPath), "sh", t.ScriptPath, t.Sum}, parts...)
}

// CleanupArgs returns the guest command that removes the script file and the
// parts of a dispatch that will not start.
func (t *Transfer) CleanupArgs(parts []string) []string {
	return append([]string{"/bin/rm", "-f", "--", t.ScriptPath}, parts...)
}

// GuestExec returns the QGA guest-exec command that runs argv[0] with the
// other elements as arguments.
func GuestExec(argv []string, captureOutput bool) string {
	cmd := struct {
		Execute   string `json:"execute"`
		Arguments struct {
			Path          string   `json:"path"`
			Arg           []string `json:"arg"`
			CaptureOutput bool     `json:"capture-output"`
		} `json:"arguments"`
	}{Execute: "guest-exec"}
	cmd.Arguments.Path = argv[0]
	cmd.Arguments.Arg = argv[1:]
	cmd.Arguments.CaptureOutput = captureOutput
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(cmd) // a struct of strings and a bool always encodes
	return strings.TrimSuffix(b.String(), "\n")
}
