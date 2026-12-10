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
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubevirtv1 "kubevirt.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// remoteMappingFixture builds a local target and a remote target that both
// name VM "vm1" in namespace "foo", plus one VRouterConfig for each.
func remoteMappingFixture(t *testing.T) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := vrouterv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add vrouterv1 scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	target := func(name string, kc *vrouterv1.KubeconfigRef) *vrouterv1.VRouterTarget {
		return &vrouterv1.VRouterTarget{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "foo"},
			Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
				Type:     vrouterv1.ProviderKubeVirt,
				KubeVirt: &vrouterv1.KubeVirtConfig{Name: "vm1", Kubeconfig: kc},
			}},
		}
	}
	config := func(name, targetName string) *vrouterv1.VRouterConfig {
		return &vrouterv1.VRouterConfig{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "foo"},
			Spec:       vrouterv1.VRouterConfigSpec{TargetRef: vrouterv1.NameRef{Name: targetName}},
		}
	}
	remoteRef := &vrouterv1.KubeconfigRef{SecretRef: vrouterv1.SecretKeyRef{Name: "remote", Key: "kubeconfig"}}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		target("local", nil), target("remote", remoteRef),
		config("cfg-local", "local"), config("cfg-remote", "remote"),
	).Build()
}

func requestNames(reqs []reconcile.Request) []string {
	names := make([]string, 0, len(reqs))
	for _, r := range reqs {
		names = append(names, r.Name)
	}
	return names
}

func wantOnly(t *testing.T, what string, reqs []reconcile.Request, name string) {
	t.Helper()
	if len(reqs) != 1 || reqs[0].Name != name || reqs[0].Namespace != "foo" {
		t.Fatalf("%s enqueued %v, want only foo/%s", what, requestNames(reqs), name)
	}
}

func localVMI() *kubevirtv1.VirtualMachineInstance {
	return &kubevirtv1.VirtualMachineInstance{ObjectMeta: metav1.ObjectMeta{Name: "vm1", Namespace: "foo"}}
}

// should not enqueue a remote target for a local VMI event, even when the
// remote target names the same VM name and namespace.
func TestVMIToVRouterTargets_SkipsRemoteTargets(t *testing.T) {
	r := &VRouterTargetReconciler{Client: remoteMappingFixture(t)}
	wantOnly(t, "vmiToVRouterTargets", r.vmiToVRouterTargets(t.Context(), localVMI()), "local")
}

func TestVMIToVRouterConfigs_SkipsRemoteTargets(t *testing.T) {
	r := &VRouterConfigReconciler{Client: remoteMappingFixture(t)}
	wantOnly(t, "vmiToVRouterConfigs", r.vmiToVRouterConfigs(t.Context(), localVMI()), "cfg-local")
}

func kubeconfigSecretMeta(name string) *metav1.PartialObjectMetadata {
	return &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "foo"}}
}

// should enqueue the targets and configs that reference a changed kubeconfig
// Secret, and nothing for an unrelated Secret.
func TestSecretMapping_KubeconfigReferences(t *testing.T) {
	cl := remoteMappingFixture(t)
	tr := &VRouterTargetReconciler{Client: cl}
	cr := &VRouterConfigReconciler{Client: cl}

	wantOnly(t, "secretToVRouterTargets", tr.secretToVRouterTargets(t.Context(), kubeconfigSecretMeta("remote")), "remote")
	wantOnly(t, "secretToVRouterConfigs", cr.secretToVRouterConfigs(t.Context(), kubeconfigSecretMeta("remote")), "cfg-remote")

	if reqs := tr.secretToVRouterTargets(t.Context(), kubeconfigSecretMeta("other")); len(reqs) != 0 {
		t.Fatalf("secretToVRouterTargets enqueued %v for an unrelated Secret, want none", requestNames(reqs))
	}
	if reqs := cr.secretToVRouterConfigs(t.Context(), kubeconfigSecretMeta("other")); len(reqs) != 0 {
		t.Fatalf("secretToVRouterConfigs enqueued %v for an unrelated Secret, want none", requestNames(reqs))
	}
}
