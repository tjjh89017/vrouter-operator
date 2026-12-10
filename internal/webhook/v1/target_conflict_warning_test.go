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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

func warnTarget(name string) *vrouterv1.VRouterTarget {
	return &vrouterv1.VRouterTarget{ObjectMeta: metaObj(name)}
}

func warnConfig(name, target string) *vrouterv1.VRouterConfig {
	return &vrouterv1.VRouterConfig{
		ObjectMeta: metaObj(name),
		Spec:       vrouterv1.VRouterConfigSpec{TargetRef: vrouterv1.NameRef{Name: target}},
	}
}

func warnBinding(name string, targets ...string) *vrouterv1.VRouterBinding {
	b := &vrouterv1.VRouterBinding{
		ObjectMeta: metaObj(name),
		Spec:       vrouterv1.VRouterBindingSpec{TemplateRefs: []vrouterv1.NameRef{{Name: "tmpl"}}},
	}
	for _, t := range targets {
		b.Spec.TargetRefs = append(b.Spec.TargetRefs, vrouterv1.NameRef{Name: t})
	}
	return b
}

func ownedBy(cfg *vrouterv1.VRouterConfig, binding string) *vrouterv1.VRouterConfig {
	cfg.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: vrouterv1.GroupVersion.String(), Kind: "VRouterBinding", Name: binding, UID: "u",
		Controller: ptr.To(true),
	}}
	return cfg
}

func TestVRouterConfigValidateCreate_WarnsOnSecondConfigForTarget(t *testing.T) {
	cl := newTestClient(t, warnTarget("r1"), warnTarget("r2"), warnConfig("first", "r1"))
	v := &VRouterConfigCustomValidator{Client: cl}

	warnings, err := v.ValidateCreate(context.Background(), warnConfig("second", "r1"))
	if err != nil {
		t.Fatalf("ValidateCreate rejected the config: %v", err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "VRouterConfig tenant-a/first") {
		t.Fatalf("warnings = %q, want one that names tenant-a/first", warnings)
	}

	warnings, err = v.ValidateCreate(context.Background(), warnConfig("alone", "r2"))
	if err != nil || len(warnings) != 0 {
		t.Fatalf("ValidateCreate on a free target = %q, %v; want no warning, no error", warnings, err)
	}
}

func TestVRouterConfigValidateUpdate_WarnsOnlyOnRetarget(t *testing.T) {
	cl := newTestClient(t, warnTarget("r1"), warnTarget("r2"), warnConfig("first", "r1"), warnConfig("second", "r1"))
	v := &VRouterConfigCustomValidator{Client: cl}

	same := warnConfig("second", "r1")
	same.Spec.Config = "changed"
	if warnings, err := v.ValidateUpdate(context.Background(), warnConfig("second", "r1"), same); err != nil || len(warnings) != 0 {
		t.Fatalf("update without a retarget = %q, %v; want no warning", warnings, err)
	}
	warnings, err := v.ValidateUpdate(context.Background(), warnConfig("other", "r2"), warnConfig("other", "r1"))
	if err != nil || len(warnings) != 1 {
		t.Fatalf("retarget onto a used target = %q, %v; want one warning", warnings, err)
	}
}

func TestVRouterBindingValidateCreate_WarnsOnTargetOfAnotherBinding(t *testing.T) {
	tmpl := &vrouterv1.VRouterTemplate{ObjectMeta: metaObj("tmpl")}
	cl := newTestClient(t, tmpl, warnTarget("r1"), warnTarget("r2"), warnTarget("r3"),
		warnBinding("first", "r1"),
		ownedBy(warnConfig("first.r1", "r1"), "first"),
		warnConfig("direct", "r2"),
		ownedBy(warnConfig("second.r3", "r3"), "second"),
	)
	v := &VRouterBindingCustomValidator{Client: cl}

	warnings, err := v.ValidateCreate(context.Background(), warnBinding("second", "r1", "r2", "r3"))
	if err != nil {
		t.Fatalf("ValidateCreate rejected the binding: %v", err)
	}
	joined := strings.Join(warnings, "\n")
	if len(warnings) != 2 || !strings.Contains(joined, "VRouterBinding tenant-a/first") ||
		!strings.Contains(joined, "VRouterConfig tenant-a/direct") {
		t.Fatalf("warnings = %q, want one for r1 (binding first) and one for r2 (config direct), none for r3", warnings)
	}
}
