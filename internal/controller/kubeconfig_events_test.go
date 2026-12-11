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
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// kubeconfigFixture is a fake API with a remote KubeVirt target r1, its
// kubeconfig Secret and, when withConfig is true, a config c1 of r1. The fake
// client stands for the typed cache that the provider reads the Secret from.
func kubeconfigFixture(t *testing.T, withConfig bool) (client.WithWatch, *runtime.Scheme, *corev1.Secret) {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = vrouterv1.AddToScheme(scheme)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "remote", Namespace: "default"},
		Data:       map[string][]byte{"kubeconfig": []byte("old")},
	}
	objs := []client.Object{secret, remoteTarget(vrouterv1.VRouterTargetStatus{})}
	if withConfig {
		cfg := pendingConfig()
		cfg.Finalizers = []string{vrouterv1.FinalizerName}
		objs = append(objs, cfg)
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&vrouterv1.VRouterConfig{}, &vrouterv1.VRouterTarget{}).WithObjects(objs...).Build()
	var stored corev1.Secret
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(secret), &stored); err != nil {
		t.Fatal(err)
	}
	return cl, scheme, &stored
}

// secretEvent is the metadata copy of a Secret event, as the metadata watch
// of the controllers delivers it.
func secretEvent(resourceVersion string) *metav1.PartialObjectMetadata {
	return &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{
		Name: "remote", Namespace: "default", ResourceVersion: resourceVersion,
	}}
}

// A Secret event whose version the typed cache does not show yet makes the
// target reconcile read the Secret again shortly, without a provider build;
// once the cache shows that version, the reconcile goes on.
func TestTargetReconcile_WaitsForKubeconfigInCache(t *testing.T) {
	cl, scheme, stored := kubeconfigFixture(t, false)
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r := &VRouterTargetReconciler{Client: cl, Scheme: scheme, Now: func() time.Time { return clock }}
	req := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "r1"}}

	if reqs := r.secretToVRouterTargets(t.Context(), secretEvent("newer")); len(reqs) != 1 {
		t.Fatalf("Secret event queued %v, want r1", reqs)
	}
	res, err := r.Reconcile(t.Context(), req)
	if err != nil || res.RequeueAfter != kubeconfigRecheck {
		t.Fatalf("reconcile with the cache behind = %+v, %v; want a read again after %s", res, err, kubeconfigRecheck)
	}

	r.secretToVRouterTargets(t.Context(), secretEvent(stored.ResourceVersion))
	// No remote client cache is configured, so the provider build fails and
	// the poll is tried later: the reconcile went past the wait.
	res, err = r.Reconcile(t.Context(), req)
	if err != nil || res.RequeueAfter != vmRunningPollInterval {
		t.Fatalf("reconcile with the cache caught up = %+v, %v; want the provider build", res, err)
	}
	if n := len(r.kubeconfigs.seen); n != 0 {
		t.Fatalf("%d Secret events still recorded after the cache caught up, want 0", n)
	}

	// A cache that does not catch up is not waited for without end.
	r.secretToVRouterTargets(t.Context(), secretEvent("newer"))
	clock = clock.Add(kubeconfigEventMaxAge)
	if res, _ := r.Reconcile(t.Context(), req); res.RequeueAfter == kubeconfigRecheck {
		t.Fatalf("reconcile after %s still waits for the cache", kubeconfigEventMaxAge)
	}
}

// The config controller waits for the cache in the same way.
func TestConfigReconcile_WaitsForKubeconfigInCache(t *testing.T) {
	cl, scheme, stored := kubeconfigFixture(t, true)
	r := &VRouterConfigReconciler{Client: cl, Scheme: scheme}
	req := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "c1"}}

	if reqs := r.secretToVRouterConfigs(t.Context(), secretEvent("newer")); len(reqs) != 1 {
		t.Fatalf("Secret event queued %v, want c1", reqs)
	}
	res, err := r.Reconcile(t.Context(), req)
	if err != nil || res.RequeueAfter != kubeconfigRecheck {
		t.Fatalf("reconcile with the cache behind = %+v, %v; want a read again after %s", res, err, kubeconfigRecheck)
	}

	r.secretToVRouterConfigs(t.Context(), secretEvent(stored.ResourceVersion))
	// No remote client cache is configured, so the provider build fails.
	if _, err := r.Reconcile(t.Context(), req); err == nil {
		t.Fatal("reconcile with the cache caught up returned no error, want the provider build error")
	}
}

// A Secret deleted after its event does not hold the reconcile: the read
// error is not a lag, and the provider reports the missing Secret.
func TestKubeconfigEvents_DeletedSecretDoesNotWait(t *testing.T) {
	cl, _, stored := kubeconfigFixture(t, false)
	target := remoteTarget(vrouterv1.VRouterTargetStatus{})
	var ev kubeconfigEvents
	now := time.Now()
	ev.record(secretEvent("999"), now)
	if err := cl.Delete(t.Context(), stored); err != nil {
		t.Fatal(err)
	}
	if ev.behind(t.Context(), cl, target, now) {
		t.Fatal("a deleted Secret holds the reconcile")
	}
}
