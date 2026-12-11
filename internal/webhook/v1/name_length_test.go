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

package v1

import (
	"context"
	"strings"
	"testing"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// A generated VRouterConfig carries the binding name and the target name as
// label values, which are at most 63 characters.
var (
	name63 = strings.Repeat("a", 63)
	name64 = strings.Repeat("b", 64)
)

func nameTestBinding(name string, targets ...string) *vrouterv1.VRouterBinding {
	refs := make([]vrouterv1.NameRef, 0, len(targets))
	for _, target := range targets {
		refs = append(refs, vrouterv1.NameRef{Name: target})
	}
	return &vrouterv1.VRouterBinding{
		ObjectMeta: metaObj(name),
		Spec: vrouterv1.VRouterBindingSpec{
			TemplateRefs: []vrouterv1.NameRef{{Name: "tmpl1"}},
			TargetRefs:   refs,
		},
	}
}

func TestVRouterBindingValidateCreate_NameLength(t *testing.T) {
	tmpl := &vrouterv1.VRouterTemplate{ObjectMeta: metaObj("tmpl1")}
	cl := newTestClient(t, tmpl,
		&vrouterv1.VRouterTarget{ObjectMeta: metaObj("r1")},
		&vrouterv1.VRouterTarget{ObjectMeta: metaObj(name63)},
		&vrouterv1.VRouterTarget{ObjectMeta: metaObj(name64)})
	v := &VRouterBindingCustomValidator{Client: cl}

	tests := []struct {
		name    string
		binding *vrouterv1.VRouterBinding
		wantErr string
	}{
		{name: "63-character names", binding: nameTestBinding(name63, "r1", name63)},
		{name: "64-character binding name", binding: nameTestBinding(name64, "r1"), wantErr: "metadata.name"},
		{name: "64-character target name", binding: nameTestBinding("b1", "r1", name64), wantErr: "spec.targetRefs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := v.ValidateCreate(context.Background(), tt.binding)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("expected no error, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) || !strings.Contains(err.Error(), "at most 63") {
				t.Fatalf("error = %v, want a 63-character limit on %s", err, tt.wantErr)
			}
		})
	}
}

func TestVRouterBindingValidateUpdate_NameLength_OnlyAddedTargets(t *testing.T) {
	tmpl := &vrouterv1.VRouterTemplate{ObjectMeta: metaObj("tmpl1")}
	cl := newTestClient(t, tmpl,
		&vrouterv1.VRouterTarget{ObjectMeta: metaObj("r1")},
		&vrouterv1.VRouterTarget{ObjectMeta: metaObj(name64)})
	v := &VRouterBindingCustomValidator{Client: cl}

	// A binding admitted before the rule, with a long name and a long target,
	// can still be updated when the update adds no long name.
	old := nameTestBinding(name64, name64)
	updated := nameTestBinding(name64, name64, "r1")
	if _, err := v.ValidateUpdate(context.Background(), old, updated); err != nil {
		t.Fatalf("update that adds a short target: expected no error, got %v", err)
	}

	old = nameTestBinding("b1", "r1")
	updated = nameTestBinding("b1", "r1", name64)
	_, err := v.ValidateUpdate(context.Background(), old, updated)
	if err == nil || !strings.Contains(err.Error(), "spec.targetRefs") {
		t.Fatalf("update that adds a long target: error = %v, want a spec.targetRefs name error", err)
	}
}

func TestVRouterTargetValidateCreate_NameLength(t *testing.T) {
	v := &VRouterTargetCustomValidator{}
	target := kubevirtTarget("", false)

	target.Name = name63
	if _, err := v.ValidateCreate(context.Background(), target); err != nil {
		t.Fatalf("63-character name: expected no error, got %v", err)
	}

	target.Name = name64
	_, err := v.ValidateCreate(context.Background(), target)
	if err == nil || !strings.Contains(err.Error(), "metadata.name") || !strings.Contains(err.Error(), "at most 63") {
		t.Fatalf("64-character name: error = %v, want a 63-character limit on metadata.name", err)
	}

	// The name cannot change; an existing target with a long name stays updatable.
	if _, err := v.ValidateUpdate(context.Background(), target, target); err != nil {
		t.Fatalf("update of a 64-character target: expected no error, got %v", err)
	}
}
