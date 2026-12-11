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

package template

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/Masterminds/sprig/v3"
)

// The tests below keep every allocation small: a bound under test is passed
// by a few MiB at most, so a missing bound shows as a wrong result, not as
// an out-of-memory test run.

func TestRender_RemovedFuncsNotDefined(t *testing.T) {
	for _, name := range deniedFuncs {
		t.Run(name, func(t *testing.T) {
			if _, ok := Funcs()[name]; ok {
				t.Fatalf("Funcs() still offers %q", name)
			}
			_, err := Render(fmt.Sprintf("{{ %s }}", name), map[string]any{})
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("function %q not defined", name)) {
				t.Fatalf("Render error = %v, want function %q not defined", err, name)
			}
		})
	}
}

func TestRender_KeyAndHashFuncsRemoved(t *testing.T) {
	want := []string{
		"genPrivateKey", "buildCustomCert", "genCA", "genCAWithKey", "genSelfSignedCert",
		"genSelfSignedCertWithKey", "genSignedCert", "genSignedCertWithKey",
		"bcrypt", "htpasswd", "derivePassword", "encryptAES", "decryptAES",
	}
	funcs := Funcs()
	for _, name := range want {
		if _, ok := funcs[name]; ok {
			t.Errorf("Funcs() offers %q", name)
		}
	}
}

func TestRender_OutputLimit(t *testing.T) {
	// 64 MiB of output without the limit; the render stops at 1 MiB.
	out, err := Render(`{{ range until 65536 }}{{ repeat 1024 "x" }}{{ end }}`, map[string]any{})
	if !errors.Is(err, errOutputTooLarge) {
		t.Fatalf("Render error = %v, want %v", err, errOutputTooLarge)
	}
	if out != "" {
		t.Fatalf("Render returned %d bytes with the error, want none", len(out))
	}
	if !strings.Contains(err.Error(), "rendered output passes the limit of 1048576 bytes") {
		t.Fatalf("Render error = %q, want it to give the limit", err.Error())
	}
}

func TestRender_OutputAtLimitAccepted(t *testing.T) {
	out, err := Render(fmt.Sprintf(`{{ repeat %d "x" }}`, MaxRenderedBytes), map[string]any{})
	if err != nil {
		t.Fatalf("Render of exactly MaxRenderedBytes failed: %v", err)
	}
	if len(out) != MaxRenderedBytes {
		t.Fatalf("Render returned %d bytes, want %d", len(out), MaxRenderedBytes)
	}
}

func TestBudget_BoundsTheSumOfRenders(t *testing.T) {
	var b Budget
	full := fmt.Sprintf(`{{ repeat %d "x" }}`, MaxRenderedBytes)
	for i := range MaxBindingRenderBytes / MaxRenderedBytes {
		if _, err := b.Render(full, map[string]any{}); err != nil {
			t.Fatalf("render %d within the budget failed: %v", i, err)
		}
	}
	// The next byte passes the budget; the render stops at its first write.
	out, err := b.Render(`x{{ range until 65536 }}{{ repeat 1024 "x" }}{{ end }}`, map[string]any{})
	if !errors.Is(err, errBindingOutputTooLarge) {
		t.Fatalf("render past the budget: output of %d bytes, error %v; want %v", len(out), err, errBindingOutputTooLarge)
	}
	if !strings.Contains(err.Error(), "16777216 bytes in total") {
		t.Fatalf("error = %q, want it to give the limit", err.Error())
	}
	// An empty render still fits.
	if _, err := b.Render(`{{ if false }}x{{ end }}`, map[string]any{}); err != nil {
		t.Fatalf("empty render after a full budget failed: %v", err)
	}
}

func TestBudget_KeepsTheSingleRenderLimit(t *testing.T) {
	var b Budget
	_, err := b.Render(fmt.Sprintf(`{{ repeat %d "x" }}x`, MaxRenderedBytes), map[string]any{})
	if !errors.Is(err, errOutputTooLarge) {
		t.Fatalf("error = %v, want %v", err, errOutputTooLarge)
	}
	// A failed render does not use the budget.
	if b.used != 0 {
		t.Fatalf("used = %d after a failed render, want 0", b.used)
	}
}

func TestRender_BoundedFuncs(t *testing.T) {
	// Each template builds a value past the limit without writing it, so
	// only the bound of the function can fail the render. Without the bound
	// none of them allocates more than a few MiB.
	over := MaxRenderedBytes + 1
	tests := []struct {
		name, tmpl string
	}{
		{"repeat", fmt.Sprintf(`{{ $x := repeat %d "x" }}ok`, over)},
		{"repeat", `{{ $x := repeat 9223372036854775807 "xx" }}ok`},
		{"indent", fmt.Sprintf(`{{ $x := indent %d "x" }}ok`, over)},
		{"nindent", fmt.Sprintf(`{{ $x := nindent %d "a\nb" }}ok`, MaxRenderedBytes/2)},
		{"until", `{{ $x := until 65537 }}ok`},
		{"until", `{{ $x := until -65537 }}ok`},
		{"untilStep", `{{ $x := untilStep 0 131074 2 }}ok`},
		{"seq", `{{ $x := seq 65537 }}ok`},
		{"seq", `{{ $x := seq 0 65536 }}ok`},
		{"randAlphaNum", fmt.Sprintf(`{{ $x := randAlphaNum %d }}ok`, over)},
		{"randAlpha", fmt.Sprintf(`{{ $x := randAlpha %d }}ok`, over)},
		{"randAscii", fmt.Sprintf(`{{ $x := randAscii %d }}ok`, over)},
		{"randNumeric", fmt.Sprintf(`{{ $x := randNumeric %d }}ok`, over)},
		{"randBytes", fmt.Sprintf(`{{ $x := randBytes %d }}ok`, MaxRenderedBytes/4*3+1)},
	}
	for _, tt := range tests {
		t.Run(tt.tmpl, func(t *testing.T) {
			out, err := Render(tt.tmpl, map[string]any{})
			if err == nil {
				t.Fatalf("Render = %q, want an error", out)
			}
			if !strings.Contains(err.Error(), "error calling "+tt.name) || !strings.Contains(err.Error(), "the limit of") {
				t.Fatalf("Render error = %q, want %s to fail on its limit", err.Error(), tt.name)
			}
		})
	}
}

func TestRender_BoundedFuncsAtLimit(t *testing.T) {
	tests := []struct {
		tmpl string
		want int
	}{
		{`{{ len (until 65536) }}`, 65536},
		{`{{ len (untilStep 0 131072 2) }}`, 65536},
		{`{{ len (splitList " " (seq 65536)) }}`, 65536},
		{fmt.Sprintf(`{{ len (repeat %d "abcd") }}`, MaxRenderedBytes/4), MaxRenderedBytes},
		{fmt.Sprintf(`{{ len (indent %d "x") }}`, MaxRenderedBytes-1), MaxRenderedBytes},
		{`{{ len (randAlpha 4096) }}`, 4096},
		{fmt.Sprintf(`{{ len (randBytes %d) }}`, MaxRenderedBytes/4*3), MaxRenderedBytes},
	}
	for _, tt := range tests {
		t.Run(tt.tmpl, func(t *testing.T) {
			out, err := Render(tt.tmpl, map[string]any{})
			if err != nil {
				t.Fatalf("Render failed: %v", err)
			}
			if out != fmt.Sprint(tt.want) {
				t.Fatalf("Render = %s, want %d", out, tt.want)
			}
		})
	}
}

// TestBoundedFuncs_SameResultAsSprig checks that the bounded forms give the
// result of the sprig functions they replace for ranges below the limit.
func TestBoundedFuncs_SameResultAsSprig(t *testing.T) {
	orig := sprig.TxtFuncMap()
	origUntil := orig["until"].(func(int) []int)
	origUntilStep := orig["untilStep"].(func(int, int, int) []int)
	origSeq := orig["seq"].(func(...int) string)
	origRepeat := orig["repeat"].(func(int, string) string)
	origIndent := orig["indent"].(func(int, string) string)
	origNindent := orig["nindent"].(func(int, string) string)

	for a := -7; a <= 7; a++ {
		got, err := until(a)
		if err != nil || !reflect.DeepEqual(got, origUntil(a)) {
			t.Fatalf("until(%d) = %v, %v; sprig gives %v", a, got, err, origUntil(a))
		}
		for b := -7; b <= 7; b++ {
			if got, err := seq(a, b); err != nil || got != origSeq(a, b) {
				t.Fatalf("seq(%d, %d) = %q, %v; sprig gives %q", a, b, got, err, origSeq(a, b))
			}
			for c := -4; c <= 4; c++ {
				got, err := untilStep(a, b, c)
				if err != nil || !reflect.DeepEqual(got, origUntilStep(a, b, c)) {
					t.Fatalf("untilStep(%d, %d, %d) = %v, %v; sprig gives %v", a, b, c, got, err, origUntilStep(a, b, c))
				}
				if got, err := seq(a, c, b); err != nil || got != origSeq(a, c, b) {
					t.Fatalf("seq(%d, %d, %d) = %q, %v; sprig gives %q", a, c, b, got, err, origSeq(a, c, b))
				}
			}
		}
		if got, err := seq(a); err != nil || got != origSeq(a) {
			t.Fatalf("seq(%d) = %q, %v; sprig gives %q", a, got, err, origSeq(a))
		}
	}
	if got, err := seq(); err != nil || got != origSeq() {
		t.Fatalf("seq() = %q, %v; sprig gives %q", got, err, origSeq())
	}
	if got, err := seq(1, 2, 3, 4); err != nil || got != origSeq(1, 2, 3, 4) {
		t.Fatalf("seq(1, 2, 3, 4) = %q, %v; sprig gives %q", got, err, origSeq(1, 2, 3, 4))
	}
	for _, s := range []string{"", "a", "a\nb", "a\n\nb\n"} {
		for n := 0; n <= 3; n++ {
			if got, err := repeat(n, s); err != nil || got != origRepeat(n, s) {
				t.Fatalf("repeat(%d, %q) = %q, %v; sprig gives %q", n, s, got, err, origRepeat(n, s))
			}
			if got, err := indent(n, s); err != nil || got != origIndent(n, s) {
				t.Fatalf("indent(%d, %q) = %q, %v; sprig gives %q", n, s, got, err, origIndent(n, s))
			}
			if got, err := nindent(n, s); err != nil || got != origNindent(n, s) {
				t.Fatalf("nindent(%d, %q) = %q, %v; sprig gives %q", n, s, got, err, origNindent(n, s))
			}
		}
	}
}

// TestUntilStep_EndOfIntRange checks a range at the end of the int range,
// where the loop variable of sprig's untilStep overflows and its loop does
// not end. It is not run against sprig.
func TestUntilStep_EndOfIntRange(t *testing.T) {
	got, err := untilStep(math.MaxInt-10, math.MaxInt, 20)
	if err != nil || !reflect.DeepEqual(got, []int{math.MaxInt - 10}) {
		t.Fatalf("untilStep(MaxInt-10, MaxInt, 20) = %v, %v", got, err)
	}
	got, err = untilStep(math.MinInt+10, math.MinInt, -20)
	if err != nil || !reflect.DeepEqual(got, []int{math.MinInt + 10}) {
		t.Fatalf("untilStep(MinInt+10, MinInt, -20) = %v, %v", got, err)
	}
	got, err = untilStep(math.MinInt, math.MaxInt, math.MaxInt)
	if err != nil || !reflect.DeepEqual(got, []int{math.MinInt, -1, math.MaxInt - 1}) {
		t.Fatalf("untilStep(MinInt, MaxInt, MaxInt) = %v, %v", got, err)
	}
	if _, err := untilStep(math.MinInt, math.MaxInt, 1); err == nil {
		t.Fatalf("untilStep over the whole int range gave no error")
	}
}

func TestRender_NegativeCountsFail(t *testing.T) {
	for _, tmpl := range []string{`{{ repeat -1 "x" }}`, `{{ indent -1 "x" }}`, `{{ nindent -1 "x" }}`} {
		if out, err := Render(tmpl, map[string]any{}); err == nil {
			t.Fatalf("Render(%s) = %q, want an error", tmpl, out)
		}
	}
}
