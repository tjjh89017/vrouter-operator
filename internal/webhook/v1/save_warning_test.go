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

	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

func daemonTarget(name string) *vrouterv1.VRouterTarget {
	return &vrouterv1.VRouterTarget{
		ObjectMeta: metaObj(name),
		Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
			Type:   vrouterv1.ProviderVRouterDaemon,
			Daemon: &vrouterv1.DaemonConfig{Address: "server:50052", AgentID: "agent"},
		}},
	}
}

func kubevirtTargetNamed(name string) *vrouterv1.VRouterTarget {
	return &vrouterv1.VRouterTarget{
		ObjectMeta: metaObj(name),
		Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
			Type:     vrouterv1.ProviderKubeVirt,
			KubeVirt: &vrouterv1.KubeVirtConfig{Name: "vm"},
		}},
	}
}

// saveWarningsOf returns the warnings that mention spec.save.
func saveWarningsOf(warnings admission.Warnings) []string {
	var out []string
	for _, w := range warnings {
		if strings.Contains(w, "spec.save") {
			out = append(out, w)
		}
	}
	return out
}

func TestVRouterConfigValidate_SaveFalseDaemonWarning(t *testing.T) {
	tests := []struct {
		name   string
		target *vrouterv1.VRouterTarget
		save   *bool
		warn   bool
	}{
		{name: "daemon, save false", target: daemonTarget("r1"), save: ptr.To(false), warn: true},
		{name: "daemon, save true", target: daemonTarget("r1"), save: ptr.To(true)},
		{name: "daemon, save unset", target: daemonTarget("r1")},
		{name: "kubevirt, save false", target: kubevirtTargetNamed("r1"), save: ptr.To(false)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := &VRouterConfigCustomValidator{Client: newTestClient(t, tt.target)}
			cfg := &vrouterv1.VRouterConfig{
				ObjectMeta: metaObj("c1"),
				Spec:       vrouterv1.VRouterConfigSpec{TargetRef: vrouterv1.NameRef{Name: "r1"}, Save: tt.save},
			}
			old := cfg.DeepCopy()
			old.Spec.Save = nil

			createWarnings, err := v.ValidateCreate(context.Background(), cfg)
			if err != nil {
				t.Fatalf("create: unexpected error %v", err)
			}
			updateWarnings, err := v.ValidateUpdate(context.Background(), old, cfg)
			if err != nil {
				t.Fatalf("update: unexpected error %v", err)
			}
			for op, warnings := range map[string]admission.Warnings{"create": createWarnings, "update": updateWarnings} {
				got := saveWarningsOf(warnings)
				if tt.warn && (len(got) != 1 || !strings.Contains(got[0], "vrouter-daemon") || !strings.Contains(got[0], "r1")) {
					t.Fatalf("%s: warnings = %q, want one save warning for r1", op, warnings)
				}
				if !tt.warn && len(got) != 0 {
					t.Fatalf("%s: warnings = %q, want no save warning", op, warnings)
				}
			}
		})
	}
}

func TestVRouterBindingValidate_SaveFalseDaemonWarning(t *testing.T) {
	tmpl := &vrouterv1.VRouterTemplate{ObjectMeta: metaObj("tmpl1")}
	cl := newTestClient(t, tmpl, kubevirtTargetNamed("kv"), daemonTarget("d1"))
	v := &VRouterBindingCustomValidator{Client: cl}
	binding := &vrouterv1.VRouterBinding{
		ObjectMeta: metaObj("b1"),
		Spec: vrouterv1.VRouterBindingSpec{
			TemplateRefs: []vrouterv1.NameRef{{Name: "tmpl1"}},
			TargetRefs:   []vrouterv1.NameRef{{Name: "kv"}, {Name: "d1"}},
			Save:         ptr.To(false),
		},
	}
	old := binding.DeepCopy()
	old.Spec.Save = ptr.To(true)

	createWarnings, err := v.ValidateCreate(context.Background(), binding)
	if err != nil {
		t.Fatalf("create: unexpected error %v", err)
	}
	updateWarnings, err := v.ValidateUpdate(context.Background(), old, binding)
	if err != nil {
		t.Fatalf("update: unexpected error %v", err)
	}
	for op, warnings := range map[string]admission.Warnings{"create": createWarnings, "update": updateWarnings} {
		got := saveWarningsOf(warnings)
		if len(got) != 1 || !strings.Contains(got[0], "d1") {
			t.Fatalf("%s: warnings = %q, want one save warning for d1", op, warnings)
		}
	}

	binding.Spec.TargetRefs = []vrouterv1.NameRef{{Name: "kv"}}
	warnings, err := v.ValidateCreate(context.Background(), binding)
	if err != nil {
		t.Fatalf("create without a daemon target: unexpected error %v", err)
	}
	if got := saveWarningsOf(warnings); len(got) != 0 {
		t.Fatalf("create without a daemon target: warnings = %q, want no save warning", warnings)
	}
}

func TestSaveFalseWarnings_UnreadableTarget_NoWarning(t *testing.T) {
	cl := newTestClient(t)
	key := client.ObjectKey{Namespace: testNamespace, Name: "missing"}
	if got := saveFalseWarnings(context.Background(), cl, ptr.To(false), []client.ObjectKey{key}); len(got) != 0 {
		t.Fatalf("warnings = %q, want none for a target that cannot be read", got)
	}
}

func proxmoxTargetNamed(name string) *vrouterv1.VRouterTarget {
	return &vrouterv1.VRouterTarget{
		ObjectMeta: metaObj(name),
		Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
			Type:    vrouterv1.ProviderProxmox,
			Proxmox: &vrouterv1.ProxmoxConfig{VMID: 100, ClusterRef: vrouterv1.NameRef{Name: "pve"}},
		}},
	}
}

func TestVRouterConfigValidate_SaveFalseProxmox_NoWarning(t *testing.T) {
	v := &VRouterConfigCustomValidator{Client: newTestClient(t, proxmoxTargetNamed("r1"))}
	cfg := &vrouterv1.VRouterConfig{
		ObjectMeta: metaObj("c1"),
		Spec:       vrouterv1.VRouterConfigSpec{TargetRef: vrouterv1.NameRef{Name: "r1"}, Save: ptr.To(false)},
	}
	warnings, err := v.ValidateCreate(context.Background(), cfg)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	if got := saveWarningsOf(warnings); len(got) != 0 {
		t.Fatalf("warnings = %q, want no save warning for a Proxmox target", warnings)
	}
}

// An update that changes neither save nor the target gives no warning, so
// the writes of the operator itself (a finalizer, a generated config) add no
// log line; changing the target gives it again.
func TestVRouterConfigValidateUpdate_SaveWarningOnlyOnChange(t *testing.T) {
	v := &VRouterConfigCustomValidator{Client: newTestClient(t, daemonTarget("d1"), kubevirtTargetNamed("kv"))}
	cfg := &vrouterv1.VRouterConfig{
		ObjectMeta: metaObj("c1"),
		Spec:       vrouterv1.VRouterConfigSpec{TargetRef: vrouterv1.NameRef{Name: "d1"}, Save: ptr.To(false)},
	}
	same := cfg.DeepCopy()
	same.Finalizers = []string{vrouterv1.FinalizerName}
	warnings, err := v.ValidateUpdate(context.Background(), cfg, same)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	if got := saveWarningsOf(warnings); len(got) != 0 {
		t.Fatalf("unchanged update: warnings = %q, want no save warning", warnings)
	}

	old := cfg.DeepCopy()
	old.Spec.TargetRef.Name = "kv"
	warnings, err = v.ValidateUpdate(context.Background(), old, cfg)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	if got := saveWarningsOf(warnings); len(got) != 1 {
		t.Fatalf("update to a daemon target: warnings = %q, want one save warning", warnings)
	}
}

func TestVRouterBindingValidateUpdate_SaveWarningOnlyOnChange(t *testing.T) {
	tmpl := &vrouterv1.VRouterTemplate{ObjectMeta: metaObj("tmpl1")}
	cl := newTestClient(t, tmpl, kubevirtTargetNamed("kv"), daemonTarget("d1"))
	v := &VRouterBindingCustomValidator{Client: cl}
	binding := &vrouterv1.VRouterBinding{
		ObjectMeta: metaObj("b1"),
		Spec: vrouterv1.VRouterBindingSpec{
			TemplateRefs: []vrouterv1.NameRef{{Name: "tmpl1"}},
			TargetRefs:   []vrouterv1.NameRef{{Name: "kv"}, {Name: "d1"}},
			Save:         ptr.To(false),
		},
	}
	same := binding.DeepCopy()
	same.Finalizers = []string{vrouterv1.FinalizerName}
	warnings, err := v.ValidateUpdate(context.Background(), binding, same)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	if got := saveWarningsOf(warnings); len(got) != 0 {
		t.Fatalf("unchanged update: warnings = %q, want no save warning", warnings)
	}

	old := binding.DeepCopy()
	old.Spec.TargetRefs = []vrouterv1.NameRef{{Name: "kv"}}
	warnings, err = v.ValidateUpdate(context.Background(), old, binding)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	if got := saveWarningsOf(warnings); len(got) != 1 || !strings.Contains(got[0], "d1") {
		t.Fatalf("update that adds a daemon target: warnings = %q, want one save warning for d1", warnings)
	}
}
