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
	"fmt"
	"unicode/utf8"
)

const (
	// MaxEmbeddedText bounds a text from the router or the remote server,
	// such as a stderr or a QGA error description, inside a larger message.
	MaxEmbeddedText = 2048
	// MaxStatusMessage bounds a whole status.message or condition message.
	// The CRD limits a condition message to 32768 characters, and a longer
	// one makes the status patch fail.
	MaxStatusMessage = 8192
)

// Truncate returns s cut to at most limit bytes, at a UTF-8 boundary, with a
// marker that gives the original length. The result is at most limit bytes
// plus the marker. A shorter s is returned unchanged.
func Truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return fmt.Sprintf("%s...(truncated, %d bytes total)", s[:cut], len(s))
}
