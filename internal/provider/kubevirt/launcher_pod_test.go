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

package kubevirt

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	kubevirtv1 "kubevirt.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var launcherT0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// testVMI returns a running VMI in namespace ns on node.
func testVMI(name string, uid k8stypes.UID, node string) *kubevirtv1.VirtualMachineInstance {
	return &kubevirtv1.VirtualMachineInstance{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: uid},
		Status:     kubevirtv1.VirtualMachineInstanceStatus{Phase: kubevirtv1.Running, NodeName: node},
	}
}

type podOpt func(*corev1.Pod)

func terminating(p *corev1.Pod) {
	now := metav1.NewTime(launcherT0.Add(time.Hour))
	p.DeletionTimestamp = &now
	p.Finalizers = []string{"test/keep"}
}

// launcherPod returns a virt-launcher pod as KubeVirt creates it for vmi:
// the labels of podLabels, a controller reference to the VMI, and the
// deprecated vm.kubevirt.io/name label set to hostname.
func launcherPod(name string, vmi *kubevirtv1.VirtualMachineInstance, hostname, node string,
	phase corev1.PodPhase, age time.Duration, opts ...podOpt) *corev1.Pod {
	isController := true
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         vmi.Namespace,
			CreationTimestamp: metav1.NewTime(launcherT0.Add(age)),
			Labels: map[string]string{
				kubevirtv1.AppLabel:                          "virt-launcher",
				kubevirtv1.CreatedByLabel:                    string(vmi.UID),
				kubevirtv1.DeprecatedVirtualMachineNameLabel: hostname,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: kubevirtv1.GroupVersion.String(), Kind: "VirtualMachineInstance",
				Name: vmi.Name, UID: vmi.UID, Controller: &isController,
			}},
		},
		Spec:   corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{Phase: phase},
	}
	for _, o := range opts {
		o(p)
	}
	return p
}

// countingReader counts the Get and List requests that reach the reader.
type countingReader struct {
	client.Reader
	gets, lists int
}

func (c *countingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	c.gets++
	return c.Reader.Get(ctx, key, obj, opts...)
}

func (c *countingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	c.lists++
	return c.Reader.List(ctx, list, opts...)
}

func launcherProvider(t *testing.T, vmi *kubevirtv1.VirtualMachineInstance, objs ...client.Object) (*Provider, *countingReader) {
	t.Helper()
	cl := fake.NewClientBuilder().WithScheme(newRemoteTestScheme(t)).WithObjects(append(objs, vmi)...).Build()
	reader := &countingReader{Reader: cl}
	return New(Clients{Reader: reader}, vmi.Name, vmi.Namespace), reader
}

// TestFindVirtLauncherPod checks that the provider picks the pod that runs
// the VMI now. The fake client lists pods by name, so the "a-" prefix puts
// a pod first in the list.
func TestFindVirtLauncherPod(t *testing.T) {
	vmi := testVMI("vm1", "u1", "n1")
	other := testVMI("vm1-old", "u0", "n1")
	dotted := testVMI("vm1.lab", "u2", "n1")
	withHostname := testVMI("vm1", "u3", "n1")
	withHostname.Spec.Hostname = "router"
	migrated := testVMI("vm1", "u1", "n2")

	tests := []struct {
		name string
		vmi  *kubevirtv1.VirtualMachineInstance
		pods []client.Object
		want string // empty: ErrNoLauncherPod
	}{
		{
			name: "finished pod listed first",
			vmi:  vmi,
			pods: []client.Object{
				launcherPod("a-done", vmi, "vm1", "n1", corev1.PodSucceeded, 0),
				launcherPod("b-live", vmi, "vm1", "n1", corev1.PodRunning, time.Minute),
			},
			want: "b-live",
		},
		{
			name: "finished pod listed last",
			vmi:  vmi,
			pods: []client.Object{
				launcherPod("a-live", vmi, "vm1", "n1", corev1.PodRunning, time.Minute),
				launcherPod("b-done", vmi, "vm1", "n1", corev1.PodSucceeded, 0),
			},
			want: "a-live",
		},
		{
			name: "terminating pod is skipped",
			vmi:  vmi,
			pods: []client.Object{
				launcherPod("a-term", vmi, "vm1", "n1", corev1.PodRunning, time.Minute, terminating),
				launcherPod("b-live", vmi, "vm1", "n1", corev1.PodRunning, 0),
			},
			want: "b-live",
		},
		{
			name: "only a terminating pod",
			vmi:  vmi,
			pods: []client.Object{
				launcherPod("a-term", vmi, "vm1", "n1", corev1.PodRunning, 0, terminating),
			},
		},
		{
			name: "pod on another node than status.nodeName",
			vmi:  vmi,
			pods: []client.Object{
				launcherPod("a-n2", vmi, "vm1", "n2", corev1.PodRunning, time.Minute),
				launcherPod("b-n1", vmi, "vm1", "n1", corev1.PodRunning, 0),
			},
			want: "b-n1",
		},
		{
			name: "pod of another VMI with the same vm.kubevirt.io/name",
			vmi:  vmi,
			pods: []client.Object{
				launcherPod("a-foreign", other, "vm1", "n1", corev1.PodRunning, time.Minute),
				launcherPod("b-mine", vmi, "vm1", "n1", corev1.PodRunning, 0),
			},
			want: "b-mine",
		},
		{
			name: "VM name with a dot",
			vmi:  dotted,
			pods: []client.Object{
				launcherPod("a-dotted", dotted, "vm1", "n1", corev1.PodRunning, 0),
			},
			want: "a-dotted",
		},
		{
			name: "VM with spec.hostname",
			vmi:  withHostname,
			pods: []client.Object{
				launcherPod("a-host", withHostname, "router", "n1", corev1.PodRunning, 0),
			},
			want: "a-host",
		},
		{
			name: "no pod",
			vmi:  vmi,
		},
		{
			name: "only finished pods",
			vmi:  vmi,
			pods: []client.Object{
				launcherPod("a-done", vmi, "vm1", "n1", corev1.PodSucceeded, 0),
				launcherPod("b-failed", vmi, "vm1", "n1", corev1.PodFailed, time.Minute),
			},
		},
		{
			name: "migration in progress: source on status.nodeName",
			vmi:  vmi,
			pods: []client.Object{
				launcherPod("a-source", vmi, "vm1", "n1", corev1.PodRunning, 0),
				launcherPod("b-target", vmi, "vm1", "n2", corev1.PodRunning, time.Minute),
			},
			want: "a-source",
		},
		{
			name: "migration handed over, source still running",
			vmi:  migrated,
			pods: []client.Object{
				launcherPod("a-source", migrated, "vm1", "n1", corev1.PodRunning, 0),
				launcherPod("b-target", migrated, "vm1", "n2", corev1.PodRunning, time.Minute),
			},
			want: "b-target",
		},
		{
			name: "migration completed, source finished",
			vmi:  migrated,
			pods: []client.Object{
				launcherPod("a-source", migrated, "vm1", "n1", corev1.PodSucceeded, 0),
				launcherPod("b-target", migrated, "vm1", "n2", corev1.PodRunning, time.Minute),
			},
			want: "b-target",
		},
		{
			name: "newest running pod on the node wins",
			vmi:  vmi,
			pods: []client.Object{
				launcherPod("a-older", vmi, "vm1", "n1", corev1.PodRunning, 0),
				launcherPod("b-newer", vmi, "vm1", "n1", corev1.PodRunning, time.Minute),
			},
			want: "b-newer",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, _ := launcherProvider(t, tt.vmi, tt.pods...)
			pod, err := p.findVirtLauncherPod(t.Context())
			if tt.want == "" {
				if !errors.Is(err, ErrNoLauncherPod) {
					t.Fatalf("findVirtLauncherPod() = %v, %v; want ErrNoLauncherPod", podName(pod), err)
				}
				return
			}
			if err != nil {
				t.Fatalf("findVirtLauncherPod() error: %v", err)
			}
			if pod.Name != tt.want {
				t.Fatalf("findVirtLauncherPod() = %q, want %q", pod.Name, tt.want)
			}
		})
	}
}

func podName(p *corev1.Pod) string {
	if p == nil {
		return "<nil>"
	}
	return p.Name
}

// TestFindVirtLauncherPod_ReusesReads checks that a readiness check after
// IsVMRunning reads the VMI once and lists pods once, however many QGA
// commands it runs. A remote reader sends each of these as an API request.
func TestFindVirtLauncherPod_ReusesReads(t *testing.T) {
	vmi := testVMI("vm1", "u1", "n1")
	p, reader := launcherProvider(t, vmi, launcherPod("a-live", vmi, "vm1", "n1", corev1.PodRunning, 0))

	if running, err := p.IsVMRunning(t.Context()); err != nil || !running {
		t.Fatalf("IsVMRunning() = %v, %v; want true, nil", running, err)
	}
	for range 5 {
		if _, err := p.findVirtLauncherPod(t.Context()); err != nil {
			t.Fatalf("findVirtLauncherPod() error: %v", err)
		}
	}
	if reader.gets != 1 || reader.lists != 1 {
		t.Fatalf("reader got %d Get and %d List requests, want 1 and 1", reader.gets, reader.lists)
	}
}

// TestFindVirtLauncherPod_ReadsVMIWithoutIsVMRunning checks that the lookup
// reads the VMI itself when IsVMRunning did not run first.
func TestFindVirtLauncherPod_ReadsVMIWithoutIsVMRunning(t *testing.T) {
	vmi := testVMI("vm1", "u1", "n1")
	p, reader := launcherProvider(t, vmi, launcherPod("a-live", vmi, "vm1", "n1", corev1.PodRunning, 0))

	pod, err := p.findVirtLauncherPod(t.Context())
	if err != nil {
		t.Fatalf("findVirtLauncherPod() error: %v", err)
	}
	if pod.Name != "a-live" || reader.gets != 1 {
		t.Fatalf("findVirtLauncherPod() = %q with %d VMI Get requests, want %q with 1", pod.Name, reader.gets, "a-live")
	}
}
