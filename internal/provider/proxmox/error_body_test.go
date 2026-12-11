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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// endlessErrorServer answers every request with status and a body that never
// ends, as a broken proxy in front of PVE can. It stops writing when the
// client closes the connection or the test ends.
func endlessErrorServer(t *testing.T, status int) *httptest.Server {
	t.Helper()
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		chunk := []byte(strings.Repeat("x", 32<<10))
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	t.Cleanup(func() {
		close(stop)
		srv.Close()
	})
	return srv
}

// should read only the start of the body of an error answer and keep a short
// part of it in the error, so that an endless or huge body neither holds the
// call until its timeout nor fills the memory and the log line.
func TestErrorAnswer_BodyIsBounded(t *testing.T) {
	srv := endlessErrorServer(t, http.StatusBadGateway)
	p := &Provider{
		httpClient:  &http.Client{Timeout: 10 * time.Second},
		endpoints:   []string{srv.URL},
		tokenID:     "id",
		tokenSecret: "secret",
		vmid:        testVMID,
		cachedNode:  testNode,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, err := p.get(ctx, "/api2/json/version")
	if err == nil {
		t.Fatalf("get() = nil error, want the HTTP 502 answer")
	}
	if !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("get() = %.300v, want the HTTP 502 answer", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("get() took %v, want it to stop reading the body early", elapsed)
	}
	if n := len(err.Error()); n > 2*providertypes.MaxEmbeddedText {
		t.Fatalf("error text is %d bytes, want it bounded near %d", n, providertypes.MaxEmbeddedText)
	}
}
