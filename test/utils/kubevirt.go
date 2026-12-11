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

package utils

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2" // nolint:revive,staticcheck
	. "github.com/onsi/gomega"    // nolint:revive,staticcheck
)

// Shared timing budgets of the KubeVirt e2e suites, so every suite that boots
// VMs and drives applies uses identical, generous windows instead of drifting
// copies. NEVER assert once against a live cluster — every check that reads
// these uses Eventually/Consistently.
const (
	// VMReadyTimeout is the generous first-boot budget: guest boot +
	// qemu-guest-agent coming up on hardware-accelerated KVM.
	VMReadyTimeout = 10 * time.Minute
	// ApplyTimeout is the generous apply budget. The guest's router unit is a
	// oneshot that only settles to active(exited) ~15s AFTER AgentConnected,
	// and CheckReady polls SubState until "exited" before dispatching — so the
	// operator may legitimately spend minutes before Applied.
	ApplyTimeout = 10 * time.Minute
	ApplyPoll    = 15 * time.Second
)

// BootRouterVMOn creates a VirtualMachine named vmName (booting image) in ns
// on the cluster in kubeconfig, waits for it to reach condition=Ready and its
// VMI to reach condition=AgentConnected, then locates and returns its
// virt-launcher pod name for QGA use. An empty kubeconfig means the default
// cluster. Every KubeVirt e2e suite boots its guests through it, so the
// (generous, hardware-KVM-sized) boot budget and polling behavior can never
// drift between callers.
func BootRouterVMOn(kubeconfig, ns, vmName, image string) string {
	By(fmt.Sprintf("creating the guest virtual-router VirtualMachine %s from %s (guest version %q)",
		vmName, image, os.Getenv("E2E_ROUTER_VERSION")))
	Expect(ApplyManifestTo(kubeconfig, virtualMachineManifest(vmName, ns, image))).
		To(Succeed(), fmt.Sprintf("Failed to create the VirtualMachine %s", vmName))

	By(fmt.Sprintf("waiting for %s to become Ready (VMI created + running)", vmName))
	Eventually(func(g Gomega) {
		cmd := KubectlCmd(kubeconfig, "-n", ns, "wait",
			fmt.Sprintf("vm/%s", vmName),
			"--for", "condition=Ready",
			"--timeout", "60s",
		)
		_, err := Run(cmd)
		g.Expect(err).NotTo(HaveOccurred())
	}, VMReadyTimeout, 15*time.Second).Should(Succeed())

	By(fmt.Sprintf("waiting for the qemu-guest-agent to connect on %s (VMI AgentConnected)", vmName))
	Eventually(func(g Gomega) {
		cmd := KubectlCmd(kubeconfig, "-n", ns, "wait",
			fmt.Sprintf("vmi/%s", vmName),
			"--for", "condition=AgentConnected",
			"--timeout", "60s",
		)
		_, err := Run(cmd)
		g.Expect(err).NotTo(HaveOccurred())
	}, VMReadyTimeout, 15*time.Second).Should(Succeed())

	var launcherPod string
	By(fmt.Sprintf("locating the virt-launcher pod for %s (QGA verification)", vmName))
	Eventually(func(g Gomega) {
		cmd := KubectlCmd(kubeconfig, "-n", ns, "get", "pod",
			"-l", fmt.Sprintf("vm.kubevirt.io/name=%s", vmName),
			"-o", "jsonpath={.items[0].metadata.name}",
		)
		out, err := Run(cmd)
		g.Expect(err).NotTo(HaveOccurred())
		launcherPod = strings.TrimSpace(out)
		g.Expect(launcherPod).NotTo(BeEmpty(), "virt-launcher pod not found yet")
	}).Should(Succeed())
	return launcherPod
}

// virtualMachineManifest renders a KubeVirt VirtualMachine (runStrategy=Always)
// booting the given containerDisk image as the guest virtual router. A real VM
// (not a bare VMI) so it exercises the same object the operator targets by name.
func virtualMachineManifest(name, ns, image string) string {
	return fmt.Sprintf(`apiVersion: kubevirt.io/v1
kind: VirtualMachine
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  runStrategy: Always
  template:
    metadata:
      labels:
        kubevirt.io/vm: %[1]s
    spec:
      terminationGracePeriodSeconds: 0
      domain:
        cpu:
          cores: 2
        machine:
          type: q35
        resources:
          requests:
            memory: 1Gi
        devices:
          disks:
            - name: containerdisk
              disk:
                bus: virtio
      volumes:
        - name: containerdisk
          containerDisk:
            image: %[3]s
            imagePullPolicy: IfNotPresent
`, name, ns, image)
}

// GuestExecCommand is a qemu-guest-agent guest-exec request.
type GuestExecCommand struct {
	Execute   string             `json:"execute"`
	Arguments GuestExecArguments `json:"arguments"`
}

type GuestExecArguments struct {
	Path          string   `json:"path"`
	Arg           []string `json:"arg,omitempty"`
	CaptureOutput bool     `json:"capture-output"`
}

// QGAGuestExecOn runs a command inside the guest via QGA on the cluster in
// kubeconfig and returns its decoded stdout. It mirrors the operator's own
// runQGA: dispatch guest-exec inside the virt-launcher `compute` container with
// virsh, poll guest-exec-status until the process exits, then base64-decode
// out-data. An empty kubeconfig means the default cluster.
func QGAGuestExecOn(kubeconfig, ns, launcher, domain, path string, args ...string) (string, error) {
	payload, err := json.Marshal(GuestExecCommand{
		Execute: "guest-exec",
		Arguments: GuestExecArguments{
			Path:          path,
			Arg:           args,
			CaptureOutput: true,
		},
	})
	if err != nil {
		return "", fmt.Errorf("marshal guest-exec command: %w", err)
	}

	resp, err := VirshQGAOn(kubeconfig, ns, launcher, domain, string(payload))
	if err != nil {
		return "", fmt.Errorf("guest-exec dispatch: %w", err)
	}
	var pidResp struct {
		Return struct {
			Pid int64 `json:"pid"`
		} `json:"return"`
	}
	if err := json.Unmarshal([]byte(resp), &pidResp); err != nil {
		return "", fmt.Errorf("parse guest-exec pid from %q: %w", resp, err)
	}
	if pidResp.Return.Pid == 0 {
		return "", fmt.Errorf("no pid in guest-exec response: %s", resp)
	}

	for range 120 {
		statusPayload := fmt.Sprintf(`{"execute":"guest-exec-status","arguments":{"pid":%d}}`, pidResp.Return.Pid)
		statusResp, err := VirshQGAOn(kubeconfig, ns, launcher, domain, statusPayload)
		if err != nil {
			return "", fmt.Errorf("guest-exec-status: %w", err)
		}
		var status struct {
			Return struct {
				Exited   bool   `json:"exited"`
				ExitCode *int   `json:"exitcode"`
				Signal   int    `json:"signal"`
				OutData  string `json:"out-data"`
				ErrData  string `json:"err-data"`
			} `json:"return"`
		}
		if err := json.Unmarshal([]byte(statusResp), &status); err != nil {
			return "", fmt.Errorf("parse guest-exec-status from %q: %w", statusResp, err)
		}
		if status.Return.Exited {
			if status.Return.ExitCode == nil || *status.Return.ExitCode != 0 {
				stderr, _ := base64.StdEncoding.DecodeString(status.Return.ErrData)
				code := "none"
				if status.Return.ExitCode != nil {
					code = strconv.Itoa(*status.Return.ExitCode)
				}
				return "", fmt.Errorf("guest-exec %s did not exit with code 0 (exitCode=%s signal=%d stderr=%s)",
					path, code, status.Return.Signal, strings.TrimSpace(string(stderr)))
			}
			if status.Return.OutData == "" {
				return "", nil
			}
			decoded, err := base64.StdEncoding.DecodeString(status.Return.OutData)
			if err != nil {
				return "", fmt.Errorf("decode guest-exec out-data: %w", err)
			}
			return string(decoded), nil
		}
		time.Sleep(time.Second)
	}
	return "", fmt.Errorf("guest-exec %s timed out waiting for exit", path)
}

// VirshQGAOn issues a raw qemu-guest-agent JSON command via `virsh
// qemu-agent-command` inside the virt-launcher `compute` container — exactly how
// the operator's KubeVirt provider talks to the guest.
//
// An empty kubeconfig means the default cluster.
func VirshQGAOn(kubeconfig, ns, launcher, domain, agentJSON string) (string, error) {
	cmd := KubectlCmd(kubeconfig, "-n", ns, "exec", launcher, "-c", "compute", "--",
		"virsh", "qemu-agent-command", domain, agentJSON)
	return Run(cmd)
}
