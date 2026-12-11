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
	"fmt"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	vrotemplate "github.com/tjjh89017/vrouter-operator/internal/template"
)

// One reconcile of a binding keeps every rendered text until it writes, so
// the sum of the renders is bounded. A binding whose targets together render
// more than MaxBindingRenderBytes reports the limit and writes nothing. Each
// render stays at MaxRenderedBytes, so the test holds about 16 MiB.
func TestBinding_RenderBudgetStopsTheReconcile(t *testing.T) {
	n := vrotemplate.MaxBindingRenderBytes/vrotemplate.MaxRenderedBytes + 1
	objs := make([]client.Object, 0, n+2)
	objs = append(objs, rolloutTemplate(fmt.Sprintf(`{{ repeat %d "x" }}`, vrotemplate.MaxRenderedBytes)))
	names := make([]string, 0, n)
	for i := range n {
		name := fmt.Sprintf("r%d", i)
		names = append(names, name)
		objs = append(objs, rolloutTarget(name))
	}
	b := rolloutBinding(names, nil)
	b.Finalizers = []string{vrouterv1.FinalizerName}
	cl, scheme := newRolloutFixture(t, append(objs, b)...)
	r := &VRouterBindingReconciler{Client: cl, Scheme: scheme}

	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: bindingKey})
	if err == nil || !strings.Contains(err.Error(), "16777216 bytes in total") {
		t.Fatalf("Reconcile error = %v, want the binding render limit", err)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("target %q", names[n-1])) {
		t.Errorf("Reconcile error = %v, want it to name the target where the limit passed", err)
	}
	if cfgs := listBindingConfigs(t, cl); len(cfgs) != 0 {
		t.Fatalf("%d VRouterConfigs written, want none", len(cfgs))
	}
	c := readyCondition(readBinding(t, cl))
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != "ReconcileError" ||
		!strings.Contains(c.Message, "16777216 bytes in total") {
		t.Fatalf("Ready = %+v, want False/ReconcileError naming the limit", c)
	}
}
