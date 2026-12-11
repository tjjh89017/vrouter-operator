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
	"fmt"
	"strings"
	"testing"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// These tests exercise VRouterTemplateCustomValidator/Defaulter directly (no fake
// client, no envtest) since validateTemplateSpec only parses Go template syntax
// and never talks to the API server.

func TestVRouterTemplateValidateCreate_ValidSyntax_Accepted(t *testing.T) {
	tmpl := &vrouterv1.VRouterTemplate{
		ObjectMeta: metaObj("tmpl1"),
		Spec: vrouterv1.VRouterTemplateSpec{
			Config:   "interface {{ .IfaceName }} { address {{ .Address }} }",
			Commands: "commit\n{{- if .Save }}\nsave\n{{- end }}",
		},
	}
	v := &VRouterTemplateCustomValidator{}
	if _, err := v.ValidateCreate(context.Background(), tmpl); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
}

func TestVRouterTemplateValidateCreate_InvalidConfigSyntax_Rejected(t *testing.T) {
	tmpl := &vrouterv1.VRouterTemplate{
		ObjectMeta: metaObj("tmpl-bad-config"),
		Spec: vrouterv1.VRouterTemplateSpec{
			// Unclosed action: missing the closing "}}".
			Config: "interface {{ .IfaceName",
		},
	}
	v := &VRouterTemplateCustomValidator{}
	_, err := v.ValidateCreate(context.Background(), tmpl)
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "spec.config: invalid template syntax") {
		t.Fatalf("error = %q, want substring %q", err.Error(), "spec.config: invalid template syntax")
	}
}

func TestVRouterTemplateValidateCreate_InvalidCommandsSyntax_Rejected(t *testing.T) {
	tmpl := &vrouterv1.VRouterTemplate{
		ObjectMeta: metaObj("tmpl-bad-commands"),
		Spec: vrouterv1.VRouterTemplateSpec{
			Config: "interface eth0 { }",
			// Unclosed "if" block: no matching "{{ end }}".
			Commands: "{{ if .Save }}\nsave",
		},
	}
	v := &VRouterTemplateCustomValidator{}
	_, err := v.ValidateCreate(context.Background(), tmpl)
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "spec.commands: invalid template syntax") {
		t.Fatalf("error = %q, want substring %q", err.Error(), "spec.commands: invalid template syntax")
	}
}

func TestVRouterTemplateValidateUpdate_ValidSyntax_Accepted(t *testing.T) {
	oldTmpl := &vrouterv1.VRouterTemplate{ObjectMeta: metaObj("tmpl1")}
	newTmpl := &vrouterv1.VRouterTemplate{
		ObjectMeta: metaObj("tmpl1"),
		Spec: vrouterv1.VRouterTemplateSpec{
			Config: "interface {{ .IfaceName }} { }",
		},
	}
	v := &VRouterTemplateCustomValidator{}
	if _, err := v.ValidateUpdate(context.Background(), oldTmpl, newTmpl); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
}

func TestVRouterTemplateValidateUpdate_InvalidSyntax_Rejected(t *testing.T) {
	oldTmpl := &vrouterv1.VRouterTemplate{ObjectMeta: metaObj("tmpl1")}
	newTmpl := &vrouterv1.VRouterTemplate{
		ObjectMeta: metaObj("tmpl1"),
		Spec: vrouterv1.VRouterTemplateSpec{
			Config: "interface {{ .IfaceName",
		},
	}
	v := &VRouterTemplateCustomValidator{}
	_, err := v.ValidateUpdate(context.Background(), oldTmpl, newTmpl)
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "spec.config: invalid template syntax") {
		t.Fatalf("error = %q, want substring %q", err.Error(), "spec.config: invalid template syntax")
	}
}

// TestVRouterTemplateValidateCreate_DeniedFunc_Rejected asserts that a
// template calling a sprig function removed from the render-time FuncMap
// (see internal/template.Funcs) is rejected at admission, with an error that
// names the function. Before this test, the webhook parsed templates with the full,
// unfiltered sprig.TxtFuncMap(), so such a template was accepted here and
// only failed later at reconcile with a "function ... not defined" error,
// although admission must parse with the same sprig FuncMap used at render
// time.
func TestVRouterTemplateValidateCreate_DeniedFunc_Rejected(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config string
	}{
		{name: "env", config: `{{ env "HOME" }}`},
		{name: "expandenv", config: `{{ expandenv "$HOME" }}`},
		{name: "getHostByName", config: `{{ getHostByName "localhost" }}`},
		{name: "genPrivateKey", config: `{{ genPrivateKey "rsa" }}`},
		{name: "genCA", config: `{{ genCA "ca" 365 }}`},
		{name: "genSelfSignedCert", config: `{{ genSelfSignedCert "x" nil nil 365 }}`},
		{name: "genSignedCertWithKey", config: `{{ genSignedCertWithKey "x" nil nil 365 . . }}`},
		{name: "buildCustomCert", config: `{{ buildCustomCert "a" "b" }}`},
		{name: "bcrypt", config: `{{ bcrypt "pw" }}`},
		{name: "htpasswd", config: `{{ htpasswd "user" "pw" }}`},
		{name: "derivePassword", config: `{{ derivePassword 1 "long" "pw" "user" "site" }}`},
		{name: "encryptAES", config: `{{ encryptAES "key" "text" }}`},
		{name: "decryptAES", config: `{{ decryptAES "key" "text" }}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmpl := &vrouterv1.VRouterTemplate{
				ObjectMeta: metaObj("tmpl-denied-" + tc.name),
				Spec: vrouterv1.VRouterTemplateSpec{
					Config: tc.config,
				},
			}
			v := &VRouterTemplateCustomValidator{}
			_, err := v.ValidateCreate(context.Background(), tmpl)
			if err == nil {
				t.Fatalf("expected error for denied function %q, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), "spec.config: invalid template syntax") {
				t.Fatalf("error = %q, want substring %q", err.Error(), "spec.config: invalid template syntax")
			}
			if want := fmt.Sprintf("function %q not defined", tc.name); !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %q, want substring %q", err.Error(), want)
			}
		})
	}
}

// TestVRouterTemplateValidateCreate_BoundedFuncs_Accepted asserts that the
// functions that render replaces with bounded forms still parse at admission.
func TestVRouterTemplateValidateCreate_BoundedFuncs_Accepted(t *testing.T) {
	tmpl := &vrouterv1.VRouterTemplate{
		ObjectMeta: metaObj("tmpl-bounded-funcs"),
		Spec: vrouterv1.VRouterTemplateSpec{
			Config: `{{ repeat 2 "x" }}{{ range until 3 }}{{ end }}{{ range untilStep 0 4 2 }}{{ end }}{{ seq 3 }}` +
				`{{ indent 2 "x" }}{{ nindent 2 "x" }}{{ randAlpha 3 }}{{ randBytes 3 }}{{ now }}{{ uuidv4 }}`,
		},
	}
	v := &VRouterTemplateCustomValidator{}
	if _, err := v.ValidateCreate(context.Background(), tmpl); err != nil {
		t.Fatalf("expected the bounded functions to be accepted, got error: %v", err)
	}
}

// TestVRouterTemplateValidateCreate_AllowedSprigFunc_Accepted pins the
// positive counterpart to TestVRouterTemplateValidateCreate_DeniedFunc_Rejected:
// a template using a permitted sprig helper (default, one of the functions
// templates are meant to use) must still parse successfully at admission.
// Without this, a regression that replaced
// vrotemplate.Funcs() with an empty/stub FuncMap here (re-diverging
// validate-time from render-time, the exact bug fixed by commit 9792bc3)
// would not be caught: every existing "valid syntax" case in this file uses
// only bare field access/if/range, which parses fine even against an empty
// FuncMap.
func TestVRouterTemplateValidateCreate_AllowedSprigFunc_Accepted(t *testing.T) {
	tmpl := &vrouterv1.VRouterTemplate{
		ObjectMeta: metaObj("tmpl-allowed-func"),
		Spec: vrouterv1.VRouterTemplateSpec{
			Config: `mtu {{ .MTU | default "1500" }};`,
		},
	}
	v := &VRouterTemplateCustomValidator{}
	if _, err := v.ValidateCreate(context.Background(), tmpl); err != nil {
		t.Fatalf("expected the permitted sprig \"default\" function to be accepted, got error: %v", err)
	}
}

func TestVRouterTemplateDefault_NoopDoesNotMutateOrError(t *testing.T) {
	tmpl := &vrouterv1.VRouterTemplate{
		ObjectMeta: metaObj("tmpl1"),
		Spec: vrouterv1.VRouterTemplateSpec{
			Config:   "interface {{ .IfaceName }} { }",
			Commands: "commit",
		},
	}
	want := tmpl.DeepCopy()

	d := &VRouterTemplateCustomDefaulter{}
	if err := d.Default(context.Background(), tmpl); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if tmpl.Spec.Config != want.Spec.Config || tmpl.Spec.Commands != want.Spec.Commands {
		t.Fatalf("Default mutated spec: got %+v, want %+v", tmpl.Spec, want.Spec)
	}
}
