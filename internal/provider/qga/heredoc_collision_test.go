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
	"encoding/hex"
	"strings"
	"testing"
)

// zeroRandom makes every random delimiter part zero bytes, so the
// candidates of the delimiter are known in advance.
func zeroRandom(t *testing.T) {
	t.Helper()
	orig := delimiterRandom
	delimiterRandom = func(b []byte) (int, error) {
		clear(b)
		return len(b), nil
	}
	t.Cleanup(func() { delimiterRandom = orig })
}

// zeroCandidate returns the delimiter that size zero bytes give.
func zeroCandidate(size int) string {
	return heredocDelimiterPrefix + hex.EncodeToString(make([]byte, size))
}

// should not use a delimiter that equals a line of the config, so that the
// line cannot close the heredoc early and run the rest of the config as
// commands; it tries a longer random part instead.
func TestHeredocDelimiter_AvoidsAConfigLine(t *testing.T) {
	zeroRandom(t)
	config := "set system host-name r1\n" + zeroCandidate(16) + "\nset service ssh"
	got, err := heredocDelimiter(config)
	if err != nil {
		t.Fatalf("heredocDelimiter: %v", err)
	}
	if got == zeroCandidate(16) {
		t.Fatalf("delimiter %q equals a config line", got)
	}
	if got != zeroCandidate(32) {
		t.Fatalf("delimiter = %q, want the next, longer candidate %q", got, zeroCandidate(32))
	}

	script, err := RenderScript(config, "", true)
	if err != nil {
		t.Fatalf("RenderScript: %v", err)
	}
	body, _, _ := extractHeredocBody(t, string(script))
	if body != config {
		t.Fatalf("heredoc body = %q, want the whole config %q", body, config)
	}
}

// should give up with an error, not with a colliding delimiter, when every
// attempt collides.
func TestHeredocDelimiter_ErrorWhenEveryAttemptCollides(t *testing.T) {
	zeroRandom(t)
	var lines []string
	for i, size := 0, 16; i < heredocDelimiterAttempts; i, size = i+1, size*2 {
		lines = append(lines, zeroCandidate(size))
	}
	got, err := heredocDelimiter(strings.Join(lines, "\n"))
	if err == nil {
		t.Fatalf("heredocDelimiter = %q, nil; want an error", got)
	}
}
