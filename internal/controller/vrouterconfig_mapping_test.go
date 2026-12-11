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

package controller

import (
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

func configOn(namespace, name string, ref vrouterv1.NameRef) *vrouterv1.VRouterConfig {
	return &vrouterv1.VRouterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       vrouterv1.VRouterConfigSpec{TargetRef: ref},
	}
}

// A target event queues only the configs whose targetRef resolves to that
// target. A config of the namespace that names a target of the same name in
// another namespace, and a config of another namespace, are not queued.
func TestConfigsForTarget_MatchesResolvedTarget(t *testing.T) {
	r, _ := newFakeReconciler(t,
		configOn("default", "own", vrouterv1.NameRef{Name: "r1"}),
		configOn("default", "own-explicit", vrouterv1.NameRef{Name: "r1", Namespace: "default"}),
		configOn("default", "other-ns-ref", vrouterv1.NameRef{Name: "r1", Namespace: "other"}),
		configOn("other", "other-ns-config", vrouterv1.NameRef{Name: "r1"}),
	)
	target := &vrouterv1.VRouterTarget{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "default"}}

	got := requestNames(r.configsForTarget(t.Context(), target))
	slices.Sort(got)
	want := []string{"own", "own-explicit"}
	if !slices.Equal(got, want) {
		t.Fatalf("configsForTarget(default/r1) = %v, want %v", got, want)
	}
}
