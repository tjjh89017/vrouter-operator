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
	"fmt"
	"strconv"
	"strings"
	"text/template"

	"github.com/Masterminds/sprig/v3"
)

// MaxRenderedBytes bounds the output of one template render. Templates
// render inside the operator process, so without a bound one template could
// exhaust the operator's memory. The rendered text is stored in a
// VRouterConfig, and the API server refuses an object above its request
// limit (etcd stores at most about 1.5 MiB per object by default), so a
// longer render could never be applied. The vrouter-daemon provider could
// take up to 4 MiB over gRPC, but it gets its text from the same object, so
// this limit applies to it too; the QGA providers take at most 256 KiB.
const MaxRenderedBytes = 1 << 20

// MaxBindingRenderBytes bounds the sum of the output of every render of one
// reconcile of a VRouterBinding: every target times every template times
// config and commands. The binding keeps all of them before it writes, so
// without this bound a binding with many targets could hold many times
// MaxRenderedBytes. 16 MiB stays well below the 128 MiB memory limit that the
// chart sets for the operator.
const MaxBindingRenderBytes = 16 << 20

// maxSequenceLength bounds the number of elements that until, untilStep and
// seq produce. 65536 covers every 16-bit range that a router configuration
// iterates over, such as all port numbers or all VLAN IDs, and such a list
// takes 512 KiB.
const maxSequenceLength = 1 << 16

// deniedFuncs lists sprig helpers that templates cannot use. Templates render
// inside the operator process with its permissions and its resources:
//   - env, expandenv and getHostByName read the operator's environment, which
//     can hold injected secrets, or start DNS lookups from the operator.
//   - The key and certificate generators and the password hash functions
//     cost seconds of CPU, or tens of MiB of memory (derivePassword runs
//     scrypt), per call, so a template with many calls stalls the operator.
//     buildCustomCert only builds the CA argument of genSignedCert, and
//     encryptAES and decryptAES go with them: a router configuration has no
//     use for any of them.
var deniedFuncs = []string{
	"env", "expandenv", "getHostByName",
	"genPrivateKey", "buildCustomCert",
	"genCA", "genCAWithKey",
	"genSelfSignedCert", "genSelfSignedCertWithKey",
	"genSignedCert", "genSignedCertWithKey",
	"bcrypt", "htpasswd", "derivePassword",
	"encryptAES", "decryptAES",
}

// Funcs returns the sprig function map without deniedFuncs, and with bounded
// forms of the sprig functions whose count or range argument sets the size
// of the result. A removed function is not defined, so a template that
// calls it fails to parse. This is the only function map for templates: it
// backs Render and the VRouterTemplate validating webhook, so a template
// with a removed function is rejected at admission, with the function's
// name, instead of failing later at reconcile.
func Funcs() template.FuncMap {
	funcs := sprig.TxtFuncMap()
	for _, name := range deniedFuncs {
		delete(funcs, name)
	}
	for _, name := range []string{"randAlphaNum", "randAlpha", "randAscii", "randNumeric"} {
		funcs[name] = boundedRandString(funcs[name].(func(int) string))
	}
	randBytes := funcs["randBytes"].(func(int) (string, error))
	funcs["randBytes"] = func(count int) (string, error) {
		// randBytes returns the bytes base64 encoded: 4 characters for
		// every 3 bytes, padded.
		if count > MaxRenderedBytes/4*3 {
			return "", fmt.Errorf("%d random bytes give more base64 text than the limit of %d bytes", count, MaxRenderedBytes)
		}
		return randBytes(count)
	}
	funcs["repeat"] = repeat
	funcs["indent"] = indent
	funcs["nindent"] = nindent
	funcs["until"] = until
	funcs["untilStep"] = untilStep
	funcs["seq"] = seq
	return funcs
}

// checkSize rejects a result of size bytes that passes MaxRenderedBytes: it
// could never reach the output, and building it costs memory. The errors of
// the functions here do not name the function, because text/template adds
// "error calling <name>:" in front of them.
func checkSize(size int) error {
	if size > MaxRenderedBytes {
		return fmt.Errorf("a result of %d bytes passes the limit of %d bytes", size, MaxRenderedBytes)
	}
	return nil
}

func boundedRandString(fn func(int) string) func(int) (string, error) {
	return func(count int) (string, error) {
		if err := checkSize(count); err != nil {
			return "", err
		}
		return fn(count), nil
	}
}

// repeat is sprig's repeat with a bound on the length of the result.
func repeat(count int, str string) (string, error) {
	if count < 0 {
		return "", fmt.Errorf("negative count %d", count)
	}
	if len(str) > 0 && count > MaxRenderedBytes/len(str) {
		return "", fmt.Errorf("%d copies of %d bytes pass the limit of %d bytes",
			count, len(str), MaxRenderedBytes)
	}
	return strings.Repeat(str, count), nil
}

// indent is sprig's indent with a bound on the length of the result.
func indent(spaces int, v string) (string, error) {
	if spaces < 0 {
		return "", fmt.Errorf("negative count %d", spaces)
	}
	lines := strings.Count(v, "\n") + 1
	if spaces > 0 && lines > (MaxRenderedBytes-len(v))/spaces {
		return "", fmt.Errorf("%d lines indented by %d spaces pass the limit of %d bytes",
			lines, spaces, MaxRenderedBytes)
	}
	pad := strings.Repeat(" ", spaces)
	return pad + strings.ReplaceAll(v, "\n", "\n"+pad), nil
}

// nindent is sprig's nindent with the bound of indent.
func nindent(spaces int, v string) (string, error) {
	s, err := indent(spaces, v)
	if err != nil {
		return "", err
	}
	return "\n" + s, nil
}

// until is sprig's until with the bound of untilStep.
func until(count int) ([]int, error) {
	step := 1
	if count < 0 {
		step = -1
	}
	return untilStep(0, count, step)
}

// untilStep is sprig's untilStep with a bound on the number of elements. It
// counts the elements before it builds the list, so an integer overflow of
// the loop variable cannot make it run on, as sprig's loop does near the
// end of the int range.
func untilStep(start, stop, step int) ([]int, error) {
	var span, stride uint64
	switch {
	case stop > start && step > 0:
		span, stride = uint64(stop)-uint64(start), uint64(step)
	case stop < start && step < 0:
		span, stride = uint64(start)-uint64(stop), uint64(-(step+1))+1
	default:
		return []int{}, nil
	}
	n := span / stride
	if span%stride != 0 {
		n++
	}
	if n > maxSequenceLength {
		return nil, fmt.Errorf("a sequence of %d elements passes the limit of %d elements", n, maxSequenceLength)
	}
	v := make([]int, 0, n)
	for i, k := start, uint64(0); k < n; i, k = i+step, k+1 {
		v = append(v, i)
	}
	return v, nil
}

// seq is sprig's seq with the bound of untilStep.
func seq(params ...int) (string, error) {
	var v []int
	var err error
	switch len(params) {
	case 1:
		start, end, increment := 1, params[0], 1
		if end < start {
			increment = -1
		}
		v, err = untilStep(start, end+increment, increment)
	case 2:
		start, end, step := params[0], params[1], 1
		if end < start {
			step = -1
		}
		v, err = untilStep(start, end+step, step)
	case 3:
		start, step, end, increment := params[0], params[1], params[2], 1
		if end < start {
			increment = -1
			if step > 0 {
				return "", nil
			}
		}
		v, err = untilStep(start, end+increment, step)
	default:
		return "", nil
	}
	if err != nil {
		return "", err
	}
	parts := make([]string, len(v))
	for i, n := range v {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, " "), nil
}
