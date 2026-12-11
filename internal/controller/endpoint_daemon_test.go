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
	"net"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/internal/provider/endpoint"
)

// A vrouter-daemon address that does not answer IsConnected is an
// unreachable endpoint, not DaemonUnavailable: the config waits as Pending
// with reason EndpointUnreachable, without a reconcile error, and the next
// reconcile neither calls the address nor writes.
func TestDaemonAddressUnreachable_IsEndpointUnreachable(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := vrouterv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cfg := newDaemonTestConfig()
	cfg.Finalizers = []string{vrouterv1.FinalizerName}
	target := &vrouterv1.VRouterTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "default"},
		Spec: vrouterv1.VRouterTargetSpec{Provider: vrouterv1.ProviderConfig{
			Type:   vrouterv1.ProviderVRouterDaemon,
			Daemon: &vrouterv1.DaemonConfig{Address: addr, AgentID: "agent-1"},
		}},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&vrouterv1.VRouterConfig{}).
		WithObjects(cfg, target).Build()
	clock := newSimClock()
	r := &VRouterConfigReconciler{Client: cl, Scheme: scheme, Now: clock.Now,
		Endpoints: endpoint.NewRegistry(endpoint.Options{Now: clock.Now})}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cfg)}

	res, err := r.Reconcile(t.Context(), req)
	if err != nil || res.RequeueAfter != endpointRecheckInterval {
		t.Fatalf("Reconcile() = %+v, %v; want a requeue after %s and no error", res, err, endpointRecheckInterval)
	}
	got := getC1(t, cl)
	if got.Status.Phase != vrouterv1.PhasePending ||
		reasonOf(got, vrouterv1.ConditionApplyDeferred) != reasonEndpointUnreachable ||
		reasonOf(got, vrouterv1.ConditionApplied) != reasonEndpointUnreachable {
		t.Fatalf("status = phase %q, conditions %+v; want Pending with reason %s",
			got.Status.Phase, got.Status.Conditions, reasonEndpointUnreachable)
	}
	if !strings.Contains(got.Status.Message, "(connection refused)") {
		t.Fatalf("message %q, want the cause of the outage", got.Status.Message)
	}

	clock.step(5 * time.Second)
	rv := got.ResourceVersion
	start := time.Now()
	if res, err := r.Reconcile(t.Context(), req); err != nil || res.RequeueAfter != endpointRecheckInterval {
		t.Fatalf("second Reconcile() = %+v, %v; want the recheck interval", res, err)
	}
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Fatalf("second reconcile took %v, want no call to the address", took)
	}
	if got := getC1(t, cl); got.ResourceVersion != rv {
		t.Fatal("second reconcile wrote the config, want no write in the same outage")
	}
}
