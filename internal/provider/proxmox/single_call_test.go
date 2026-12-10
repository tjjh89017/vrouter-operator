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

package proxmox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/tjjh89017/vrouter-operator/internal/provider/qga"
)

// updateSingleCall rewrites the recorded requests of the single call. The
// recording comes from the code before transfers in parts existed, so that
// the single call stays byte-equal to it.
var updateSingleCall = flag.Bool("update-single-call", false, "record the requests of the single call")

// singleCallGolden holds the recorded requests of the single call.
const singleCallGolden = "testdata/single_call_requests.json"

// recordedRequest is one API request, with the random parts of a dispatch
// replaced by fixed names.
type recordedRequest struct {
	Method      string `json:"method"`
	Path        string `json:"path"`
	ContentType string `json:"contentType"`
	BodyLen     int    `json:"bodyLen"`
	BodySHA256  string `json:"bodySHA256"`
	// Body is kept for a short request, so that a change can be read.
	Body string `json:"body,omitempty"`
}

var (
	randomScriptPath = regexp.MustCompile(`/root/vrouter-apply-[0-9a-f]{32}\.sh`)
	randomDelimiter  = regexp.MustCompile(`VROUTER_CONFIG_EOF_[0-9a-f]+`)
)

// singleCallCases are the scripts that the single call carries: a small one,
// one at the content limit, and one whose escaped body is just at the POST
// limit of older PVE.
func singleCallCases(t *testing.T) map[string][3]string {
	t.Helper()
	script, err := qga.RenderScript("x", "", true)
	if err != nil {
		t.Fatalf("RenderScript: %v", err)
	}
	over := len(script) - 1
	fill := maxFileWriteContent - over
	// Each quote that takes the place of a letter adds one escape byte to
	// the body, so the body of q quotes is the body of none plus q.
	script, err = qga.RenderScript(strings.Repeat("x", fill), "", true)
	if err != nil {
		t.Fatalf("RenderScript: %v", err)
	}
	body, err := fileWritePayload("/root/vrouter-apply-"+strings.Repeat("0", 32)+".sh", script)
	if err != nil {
		t.Fatal(err)
	}
	quotes := maxPostBody - len(body)
	cfgQuotes := strings.Repeat(`"`, quotes) + strings.Repeat("x", fill-quotes)
	return map[string][3]string{
		"small":                  {"set system host-name r1", "run show version", "save"},
		"at the content limit":   {strings.Repeat("x", fill), "", "save"},
		"body at the POST limit": {cfgQuotes, "", "save"},
	}
}

// recordSingleCall runs ExecScript for one case against a server that
// records the requests, and returns them normalized.
func recordSingleCall(t *testing.T, config, commands string, save bool) []recordedRequest {
	t.Helper()
	var mu sync.Mutex
	var reqs []recordedRequest
	p, srv := newCachedNodeProvider(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		norm := randomDelimiter.ReplaceAll(randomScriptPath.ReplaceAll(body,
			[]byte("/root/vrouter-apply-SCRIPT.sh")), []byte("VROUTER_CONFIG_EOF_DELIM"))
		sum := sha256.Sum256(norm)
		rec := recordedRequest{Method: r.Method, Path: r.URL.RequestURI(), ContentType: r.Header.Get("Content-Type"),
			BodyLen: len(norm), BodySHA256: hex.EncodeToString(sum[:])}
		if len(norm) <= 1024 {
			rec.Body = string(norm)
		}
		mu.Lock()
		reqs = append(reqs, rec)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"data":{"pid":5}}`))
	}))
	defer srv.Close()
	if _, err := p.ExecScript(context.Background(), config, commands, save); err != nil {
		t.Fatalf("ExecScript: %v", err)
	}
	return reqs
}

// should send a script that fits in one agent/file-write with exactly the
// requests of the code before transfers in parts: the same file-write body
// (raw content, no encode), the same path and the same /bin/vbash command.
func TestExecScript_SingleCallMatchesRecordedRequests(t *testing.T) {
	got := map[string][]recordedRequest{}
	for name, c := range singleCallCases(t) {
		got[name] = recordSingleCall(t, c[0], c[1], c[2] == "save")
	}
	if *updateSingleCall {
		data, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(singleCallGolden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(singleCallGolden, append(data, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	data, err := os.ReadFile(singleCallGolden)
	if err != nil {
		t.Fatal(err)
	}
	var want map[string][]recordedRequest
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	if len(want) != len(got) {
		t.Fatalf("recorded cases %d, run cases %d", len(want), len(got))
	}
	for name, w := range want {
		g := got[name]
		if len(g) != len(w) {
			t.Fatalf("%s: %d requests, want %d: %+v", name, len(g), len(w), g)
		}
		for i := range w {
			if g[i] != w[i] {
				t.Errorf("%s: request %d = %+v\nwant %+v", name, i+1, g[i], w[i])
			}
		}
	}
}
