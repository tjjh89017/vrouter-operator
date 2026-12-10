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

package types

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncate(t *testing.T) {
	short := strings.Repeat("e", 10)
	if got := Truncate(short, 10); got != short {
		t.Fatalf("Truncate changed a string at the limit: %q", got)
	}
	got := Truncate(strings.Repeat("e", 100000), MaxEmbeddedText)
	if !strings.HasPrefix(got, strings.Repeat("e", MaxEmbeddedText)) ||
		!strings.HasSuffix(got, "...(truncated, 100000 bytes total)") {
		t.Fatalf("Truncate(100000 bytes) = %q..., want %d bytes and a truncation marker", got[:40], MaxEmbeddedText)
	}
	if len(got) > MaxEmbeddedText+64 {
		t.Fatalf("truncated length = %d, want about %d", len(got), MaxEmbeddedText)
	}
}

// should not split a multi-byte character at the cut.
func TestTruncate_UTF8Boundary(t *testing.T) {
	s := strings.Repeat("é", 100) // 2 bytes each
	got := Truncate(s, 5)
	if !utf8.ValidString(got) || !strings.HasPrefix(got, "éé...") {
		t.Fatalf("Truncate = %q, want two whole characters and a marker", got)
	}
}
