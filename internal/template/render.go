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
	"bytes"
	"encoding/json"
	"fmt"
	"text/template"

	"dario.cat/mergo"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

// errOutputTooLarge reports a render whose output passes MaxRenderedBytes.
var errOutputTooLarge = fmt.Errorf("rendered output passes the limit of %d bytes", MaxRenderedBytes)

// errBindingOutputTooLarge reports renders whose sum passes
// MaxBindingRenderBytes.
var errBindingOutputTooLarge = fmt.Errorf("rendered output of this binding passes the limit of %d bytes in total",
	MaxBindingRenderBytes)

// limitedWriter keeps at most limit bytes and fails the write that would pass
// it with err, which stops the template execution.
type limitedWriter struct {
	buf   bytes.Buffer
	limit int
	err   error
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if w.buf.Len()+len(p) > w.limit {
		return 0, w.err
	}
	return w.buf.Write(p)
}

// Render executes a Go text/template with the functions of Funcs against the
// given data map. A render whose output passes MaxRenderedBytes fails.
func Render(tmplStr string, data map[string]any) (string, error) {
	return render(tmplStr, data, &limitedWriter{limit: MaxRenderedBytes, err: errOutputTooLarge})
}

// Budget bounds the sum of the output of several renders to
// MaxBindingRenderBytes. Use one Budget for all renders of one reconcile of
// a binding. The zero value is ready to use.
type Budget struct {
	used int
}

// Render is Render that also fails when the output of this render and of the
// earlier renders of b together pass MaxBindingRenderBytes. It fails at the
// write that passes the limit, so the render stops early.
func (b *Budget) Render(tmplStr string, data map[string]any) (string, error) {
	w := &limitedWriter{limit: MaxRenderedBytes, err: errOutputTooLarge}
	if left := MaxBindingRenderBytes - b.used; left < w.limit {
		w.limit, w.err = left, errBindingOutputTooLarge
	}
	out, err := render(tmplStr, data, w)
	if err != nil {
		return "", err
	}
	b.used += len(out)
	return out, nil
}

func render(tmplStr string, data map[string]any, out *limitedWriter) (string, error) {
	tmpl, err := template.New("").Funcs(Funcs()).Parse(tmplStr)
	if err != nil {
		return "", fmt.Errorf("parse template: %w", err)
	}
	if err := tmpl.Execute(out, data); err != nil {
		return "", fmt.Errorf("execute template: %w", err)
	}
	return out.buf.String(), nil
}

// MergeParams deep-merges base and override JSON params.
// override takes priority; slices are replaced (not appended).
// Either or both may be nil/empty — treated as empty object.
func MergeParams(base, override apiextensionsv1.JSON) (map[string]any, error) {
	baseMap, err := jsonToMap(base)
	if err != nil {
		return nil, fmt.Errorf("decode base params: %w", err)
	}
	overMap, err := jsonToMap(override)
	if err != nil {
		return nil, fmt.Errorf("decode override params: %w", err)
	}
	// mergo.WithOverride makes override zero values (false, "", 0) win over
	// base values, not just non-zero ones. Once JSON is decoded there is no
	// way to distinguish "explicitly set to false" from "absent", so a
	// truthy base default (e.g. firewall.enabled: true) can be silently
	// turned off by an override that merely mentions the key. See
	// merge_params_test.go for characterization tests pinning this
	// behavior.
	if err := mergo.Merge(&baseMap, overMap,
		mergo.WithOverride,
		mergo.WithOverrideEmptySlice,
	); err != nil {
		return nil, fmt.Errorf("merge params: %w", err)
	}
	return baseMap, nil
}

// MergeParamsLayers folds an ordered sequence of JSON params layers into a
// single map using MergeParams' merge semantics: the first layer is the base
// and each subsequent layer overrides the accumulated result so far, so the
// last layer given has the highest priority overall. It is the caller's
// responsibility to order layers lowest-priority-first (e.g. VRouterBinding's
// onChange passes paramsRefs in list order, then binding.Params, then
// target.Params, so target.Params wins over everything). An empty layers
// list returns an empty map. This does not change MergeParams' own two-arg
// signature or behavior; it repeatedly calls it, re-encoding the running
// result as JSON between steps so each fold step is just another MergeParams
// call.
func MergeParamsLayers(layers ...apiextensionsv1.JSON) (map[string]any, error) {
	acc := apiextensionsv1.JSON{}
	result := map[string]any{}
	for i, layer := range layers {
		merged, err := MergeParams(acc, layer)
		if err != nil {
			return nil, fmt.Errorf("merge params layer %d: %w", i, err)
		}
		result = merged

		raw, err := json.Marshal(merged)
		if err != nil {
			return nil, fmt.Errorf("re-encode merged params after layer %d: %w", i, err)
		}
		acc = apiextensionsv1.JSON{Raw: raw}
	}
	return result, nil
}

func jsonToMap(j apiextensionsv1.JSON) (map[string]any, error) {
	if len(j.Raw) == 0 {
		return map[string]any{}, nil
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(j.Raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}
