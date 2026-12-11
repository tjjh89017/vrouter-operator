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

package e2e

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/tjjh89017/vrouter-operator/test/utils"
)

// KubeVirt provider real-data-path e2e (issue #38, item E2 — happy path only).
//
// This suite exercises the KubeVirt provider end to end against a live
// k3s+KubeVirt cluster with hardware virtualization: it boots a real
// virtual-router guest VM, points a VRouterConfig at it (via a VRouterTarget),
// and asserts the operator drives the guest to Applied/Ready, then verifies the
// applied configuration INSIDE the guest via QGA.
//
// CR wiring (minimal path that genuinely exercises CheckReady -> apply ->
// status): a single VRouterTarget + VRouterConfig pair. VRouterConfig is the CR
// the VRouterController reconciles; its spec.targetRef points at a VRouterTarget
// that carries the KubeVirt ProviderConfig (spec.provider.kubevirt.name = the
// VM name). A VRouterBinding+Template+Params chain is NOT used: it would only
// *generate* VRouterConfigs, which then reconcile through the exact same KubeVirt
// data path — adding indirection without exercising more of the provider. The
// validating webhook (internal/webhook/v1/vrouterconfig_webhook.go) requires
// spec.targetRef to resolve to an existing VRouterTarget in the SAME namespace,
// so both CRs live in the VM's namespace and the Target is created first.
//
// Guard: the whole suite is skipped unless E2E_CLUSTER=k3s, because it needs a
// real KubeVirt + KVM node. The default Kind suite must never run it.
//
// Shared timing budgets. Package-level (rather than per-Describe-local) so
// both this suite and the rollout-e2e suite (test/e2e/rollout_e2e_test.go),
// which boots VMs and drives applies the same way, use identical, generous
// windows instead of drifting copies. NEVER assert once against a live
// cluster — every check that reads these uses Eventually/Consistently.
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
	// failTimeout is the failure-path budget. A genuine commit-time rejection
	// surfaces within seconds of the operator dispatching the exec, so the
	// generous 10m ApplyTimeout only wastes CI time here — 4m still absorbs
	// scheduling/QGA latency while failing fast if the config is wrong.
	failTimeout = 4 * time.Minute
)

// Structured so item E3 can append a failure-path It(...) to the same Describe.
var _ = Describe("KubeVirt provider data path", Ordered, Label("kubevirt-e2e"), func() {
	const (
		// The VM, VRouterTarget and VRouterConfig all live here. The KubeVirt
		// provider resolves kubevirt.namespace to the VRouterTarget's own
		// namespace when omitted; keeping everything in one namespace also
		// satisfies the same-namespace targetRef webhook rule.
		kvNamespace = "default"
		vmName      = "vrouter-e2e-kubevirt"
		targetName  = "vrouter-e2e-kubevirt"
		configName  = "vrouter-e2e-kubevirt-config"
		// failConfigName is the E3 failure-path VRouterConfig. It targets the
		// same VRouterTarget/VM as the happy path but applies a config that
		// fails to commit in-guest; it is created and cleaned up inside the
		// failure-path It so it never perturbs the happy-path config CR.
		failConfigName = "vrouter-e2e-kubevirt-fail"
		// secondConfigName is a second VRouterConfig for the same
		// VRouterTarget. Only the oldest config of a target is applied, so it
		// waits until configName is deleted.
		secondConfigName = "vrouter-e2e-kubevirt-second"
		secondHostname   = "vre2esecond"

		// appliedHostname is the deterministic system host-name the config sets.
		// It is observable inside the guest: after `set system host-name` is
		// committed, the guest's live hostname reflects it. Kept purely
		// alphanumeric to stay within the router's host-name validation.
		appliedHostname = "vre2ehost"
	)

	var (
		// routerContainerDisk is the containerDisk image booted as the guest
		// virtual router. A LATER CI item (the k3s workflow) is responsible for
		// building and importing this image into the node's containerd; this
		// spec only references it by tag.
		routerContainerDisk string
		// launcherPod is the virt-launcher pod hosting the VMI; QGA commands are
		// issued via `virsh qemu-agent-command` inside its `compute` container.
		launcherPod string
		// qgaDomain is the libvirt domain name virsh addresses: "<ns>_<vm>".
		qgaDomain string
	)

	BeforeAll(func() {
		if E2ECluster != "k3s" {
			Skip("KubeVirt provider e2e requires E2E_CLUSTER=k3s (real KubeVirt + KVM); skipping on the default Kind suite")
		}

		routerContainerDisk = os.Getenv("E2E_ROUTER_CONTAINERDISK")
		if routerContainerDisk == "" {
			routerContainerDisk = "dozenos-e2e:latest"
		}
		qgaDomain = fmt.Sprintf("%s_%s", kvNamespace, vmName)

		// This suite is designed to be run on its own (the k3s CI job focuses
		// --label=kubevirt-e2e), so it deploys the operator itself rather than
		// depending on the Kind-oriented "Manager" suite's ordering.
		DeployOperator()

		launcherPod = bootRouterVM(kvNamespace, vmName, routerContainerDisk)
	})

	// Runs before AfterAll deletes the VMs, so a failed boot leaves VMI and
	// virt-launcher state in the log.
	JustAfterEach(dumpKubeVirtDiagnosticsOnFailure)

	AfterAll(func() {
		if E2ECluster != "k3s" {
			return
		}
		By("deleting the VRouterConfig")
		_, _ = utils.Run(exec.Command(
			"kubectl", "-n", kvNamespace,
			"delete", "vrouterconfig", configName, "--ignore-not-found"))
		By("deleting the VRouterTarget")
		_, _ = utils.Run(exec.Command(
			"kubectl", "-n", kvNamespace,
			"delete", "vroutertarget", targetName, "--ignore-not-found"))
		By("deleting the VirtualMachine")
		_, _ = utils.Run(exec.Command("kubectl", "-n", kvNamespace, "delete", "vm", vmName, "--ignore-not-found"))
	})

	// Runs first and deletes its own VRouterConfig at the end, so each later
	// spec finds the target without a config.
	It("dispatches an apply again while the router is busy and applies it once the guest lock is free", func() {
		checkApplyRetriedWhileGuestLocked(busyRouterGuest{
			ns: kvNamespace, target: targetName, vmName: vmName, launcher: launcherPod, domain: qgaDomain,
		})
	})

	It("drives the guest to Applied/Ready and applies the config in-guest", func() {
		By("creating the VRouterTarget that identifies the VM by name")
		Expect(ApplyManifest(vrouterTargetManifest(targetName, kvNamespace, vmName))).
			To(Succeed(), "Failed to create the VRouterTarget")

		By("creating the VRouterConfig that sets a deterministic system host-name")
		Expect(ApplyManifest(VRouterConfigManifest(configName, kvNamespace, targetName, appliedHostname))).
			To(Succeed(), "Failed to create the VRouterConfig")

		By("waiting for the VRouterConfig Applied condition to become True and observedGeneration to catch up")
		Eventually(func(g Gomega) {
			generation := GetJSONPath(g, configName, "{.metadata.generation}")
			observedGeneration := GetJSONPath(g, configName, "{.status.observedGeneration}")
			appliedStatus := GetJSONPath(g, configName,
				`{.status.conditions[?(@.type=="Applied")].status}`)

			g.Expect(observedGeneration).NotTo(BeEmpty(), "observedGeneration not set yet")
			g.Expect(observedGeneration).To(Equal(generation),
				"status.observedGeneration has not caught up with metadata.generation")
			g.Expect(appliedStatus).To(Equal("True"), "Applied condition is not True yet")
		}, ApplyTimeout, ApplyPoll).Should(Succeed())

		By("verifying the applied host-name is present in the guest via QGA")
		Eventually(func(g Gomega) {
			out, err := qgaGuestExec(kvNamespace, launcherPod, qgaDomain, "/bin/hostname")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal(appliedHostname),
				"guest hostname does not reflect the applied config yet")
		}, ApplyTimeout, ApplyPoll).Should(Succeed())

		By("verifying that the apply script removed its file, in a directory closed to other users")
		out, err := qgaGuestExec(kvNamespace, launcherPod, qgaDomain, "/usr/bin/find",
			"/root", "/tmp", "-maxdepth", "1", "-name", "vrouter-apply*.sh")
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).To(BeEmpty(), "apply script files remain in the guest")
		out, err = qgaGuestExec(kvNamespace, launcherPod, qgaDomain, "/usr/bin/stat", "-c", "%a %U", "/root")
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).To(Equal("700 root"), "mode and owner of the script directory")
	})

	It("applies only the oldest VRouterConfig of a target, and the next one after the oldest is deleted", func() {
		By("creating a second VRouterConfig for the same VRouterTarget")
		Expect(ApplyManifest(VRouterConfigManifest(secondConfigName, kvNamespace, targetName, secondHostname))).
			To(Succeed(), "Failed to create the second VRouterConfig")
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command(
				"kubectl", "-n", kvNamespace,
				"delete", "vrouterconfig", secondConfigName, "--ignore-not-found"))
		})

		By("waiting for the second config to report the target conflict, naming the first config")
		Eventually(func(g Gomega) {
			reason := GetJSONPath(g, secondConfigName, `{.status.conditions[?(@.type=="Applied")].reason}`)
			message := GetJSONPath(g, secondConfigName, `{.status.conditions[?(@.type=="Applied")].message}`)
			g.Expect(reason).To(Equal("TargetConflict"), "Applied reason; message %q", message)
			g.Expect(message).To(ContainSubstring(kvNamespace + "/" + configName))
			g.Expect(GetJSONPath(g, secondConfigName, "{.status.phase}")).To(Equal("Pending"))
		}, ApplyTimeout, ApplyPoll).Should(Succeed())

		By("verifying the guest keeps the host-name of the first config")
		Consistently(func(g Gomega) {
			out, err := qgaGuestExec(kvNamespace, launcherPod, qgaDomain, "/bin/hostname")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal(appliedHostname))
			g.Expect(GetJSONPath(g, secondConfigName, "{.status.execPID}")).To(BeEmpty())
		}, 15*time.Second, 5*time.Second).Should(Succeed())

		By("deleting the first config")
		_, err := utils.Run(exec.Command("kubectl", "-n", kvNamespace, "delete", "vrouterconfig", configName))
		Expect(err).NotTo(HaveOccurred())

		By("waiting for the second config to be applied in the guest")
		Eventually(func(g Gomega) {
			g.Expect(GetJSONPath(g, secondConfigName, `{.status.conditions[?(@.type=="Applied")].status}`)).
				To(Equal("True"))
			out, err := qgaGuestExec(kvNamespace, launcherPod, qgaDomain, "/bin/hostname")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal(secondHostname))
		}, ApplyTimeout, ApplyPoll).Should(Succeed())
	})

	// The failure-path spec runs after the configs above are deleted, so its
	// config is the only one of the target and is applied.
	It("marks the config Failed with Applied=False on a commit failure and does not auto-retry", func() {
		By("creating a VRouterConfig whose commands pass `set` but fail at `commit` in-guest")
		Expect(ApplyManifest(vrouterFailingConfigManifest(failConfigName, kvNamespace, targetName))).
			To(Succeed(), "Failed to create the failing VRouterConfig")
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command(
				"kubectl", "-n", kvNamespace,
				"delete", "vrouterconfig", failConfigName, "--ignore-not-found"))
		})

		By("waiting for the VRouterConfig to reach phase=Failed with Applied=False")
		Eventually(func(g Gomega) {
			phase := GetJSONPath(g, failConfigName, "{.status.phase}")
			appliedStatus := GetJSONPath(g, failConfigName,
				`{.status.conditions[?(@.type=="Applied")].status}`)
			// Capture the live reason/message too so a timeout log shows the
			// config's ACTUAL observed state (e.g. it wrongly reached Applied)
			// instead of a bare "timed out" — the last poll's diag is what
			// Gomega prints on failure.
			appliedReason := GetJSONPath(g, failConfigName,
				`{.status.conditions[?(@.type=="Applied")].reason}`)
			appliedMessage := GetJSONPath(g, failConfigName,
				`{.status.conditions[?(@.type=="Applied")].message}`)
			diag := fmt.Sprintf(
				"last observed: phase=%q Applied.status=%q Applied.reason=%q Applied.message=%q",
				phase, appliedStatus, appliedReason, appliedMessage)
			g.Expect(phase).To(Equal("Failed"), "phase has not reached Failed yet; %s", diag)
			g.Expect(appliedStatus).To(Equal("False"), "Applied condition is not False; %s", diag)
		}, failTimeout, ApplyPoll).Should(Succeed())

		By("recording the observedGeneration stamped for the failed dispatch")
		var failedObservedGeneration string
		Eventually(func(g Gomega) {
			failedObservedGeneration = GetJSONPath(g, failConfigName, "{.status.observedGeneration}")
			g.Expect(failedObservedGeneration).NotTo(BeEmpty(), "observedGeneration not set yet")
		}).Should(Succeed())

		// A Failed config has NO auto-retry: the controller only
		// re-dispatches on a new generation or a fresh target reboot, neither of
		// which happens here. A retry would flip phase back to Applying and set a
		// fresh execPID; on failure execPID is cleared (empty) and
		// observedGeneration is left at the generation the exec was dispatched
		// for. So the invariant of "no retry" is: phase stays Failed, execPID
		// stays empty, observedGeneration does not advance.
		By("verifying the operator does not auto-retry the Failed config over a stable window")
		Consistently(func(g Gomega) {
			phase := GetJSONPath(g, failConfigName, "{.status.phase}")
			execPID := GetJSONPath(g, failConfigName, "{.status.execPID}")
			observedGeneration := GetJSONPath(g, failConfigName, "{.status.observedGeneration}")
			g.Expect(phase).To(Equal("Failed"), "phase left Failed — operator re-dispatched")
			g.Expect(execPID).To(BeEmpty(), "execPID re-populated — operator re-dispatched an exec")
			g.Expect(observedGeneration).To(Equal(failedObservedGeneration),
				"observedGeneration advanced — operator re-dispatched")
		}, 45*time.Second, 5*time.Second).Should(Succeed())
	})
})

// DeployOperator installs the CRDs and deploys the controller-manager, then
// waits for its Deployment to report condition=Available. Shared by every
// k3s-only e2e suite's BeforeAll (kubevirt-e2e and rollout-e2e): each suite is
// designed to run standalone (the k3s CI job focuses one ginkgo label at a
// time), so each deploys the operator itself rather than depending on the
// Kind-oriented "Manager" suite's ordering. make install / make deploy are
// idempotent `kubectl apply`s (make deploy also creates the operator
// namespace), so calling this from more than one suite in the same run is
// safe.
func DeployOperator() {
	By("installing CRDs")
	_, err := utils.Run(exec.Command("make", "install"))
	Expect(err).NotTo(HaveOccurred(), "Failed to install CRDs")

	By("deploying the controller-manager")
	_, err = utils.Run(exec.Command("make", "deploy", fmt.Sprintf("IMG=%s", ProjectImage)))
	Expect(err).NotTo(HaveOccurred(), "Failed to deploy the controller-manager")

	By("waiting for the controller-manager deployment to be Available")
	Eventually(func(g Gomega) {
		cmd := exec.Command("kubectl", "wait",
			"deployment.apps/vrouter-operator-controller-manager",
			"--for", "condition=Available",
			"--namespace", OperatorNamespace,
			"--timeout", "60s",
		)
		_, err := utils.Run(cmd)
		g.Expect(err).NotTo(HaveOccurred())
	}, 5*time.Minute, 10*time.Second).Should(Succeed())
}

// bootRouterVM creates a VirtualMachine named vmName (booting image) in ns,
// waits for it to reach condition=Ready and its VMI to reach
// condition=AgentConnected, then locates and returns its virt-launcher pod
// name for QGA use. Shared by kubevirt-e2e's single-VM BeforeAll,
// rollout-e2e's two-VM BeforeAll, and rollout-e2e's delete+recreate
// reboot-re-dispatch spec, so the (generous, hardware-KVM-sized) boot budget
// and polling behavior can never drift between callers.
func bootRouterVM(ns, vmName, image string) string { //nolint:unparam // ns kept explicit for reuse
	return BootRouterVMOn("", ns, vmName, image)
}

// BootRouterVMOn is bootRouterVM against the cluster in kubeconfig; an empty
// kubeconfig means the default cluster.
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
		_, err := utils.Run(cmd)
		g.Expect(err).NotTo(HaveOccurred())
	}, VMReadyTimeout, 15*time.Second).Should(Succeed())

	By(fmt.Sprintf("waiting for the qemu-guest-agent to connect on %s (VMI AgentConnected)", vmName))
	Eventually(func(g Gomega) {
		cmd := KubectlCmd(kubeconfig, "-n", ns, "wait",
			fmt.Sprintf("vmi/%s", vmName),
			"--for", "condition=AgentConnected",
			"--timeout", "60s",
		)
		_, err := utils.Run(cmd)
		g.Expect(err).NotTo(HaveOccurred())
	}, VMReadyTimeout, 15*time.Second).Should(Succeed())

	var launcherPod string
	By(fmt.Sprintf("locating the virt-launcher pod for %s (QGA verification)", vmName))
	Eventually(func(g Gomega) {
		cmd := KubectlCmd(kubeconfig, "-n", ns, "get", "pod",
			"-l", fmt.Sprintf("vm.kubevirt.io/name=%s", vmName),
			"-o", "jsonpath={.items[0].metadata.name}",
		)
		out, err := utils.Run(cmd)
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

// vrouterTargetManifest renders a VRouterTarget whose KubeVirt ProviderConfig
// identifies the VM by name (spec.provider.kubevirt.name).
func vrouterTargetManifest(name, ns, vmName string) string {
	return fmt.Sprintf(`apiVersion: vrouter.kojuro.date/v1
kind: VRouterTarget
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  provider:
    type: kubevirt
    kubevirt:
      name: %[3]s
      namespace: %[2]s
`, name, ns, vmName)
}

// vrouterTargetWithParamsManifest renders a VRouterTarget like
// vrouterTargetManifest, plus spec.params.hostname — the highest-priority
// params layer (it overrides paramsRefs and binding.params), for use with a
// VRouterBinding whose template renders `{{ .hostname }}`
// (vrouterTemplateManifest below). Kept as a
// separate helper rather than changing vrouterTargetManifest's signature, so
// existing kubevirt-e2e callers are unaffected.
//
//nolint:unparam // ns mirrors vrouterTargetManifest's signature
func vrouterTargetWithParamsManifest(name, ns, vmName, hostname string) string {
	return fmt.Sprintf(`apiVersion: vrouter.kojuro.date/v1
kind: VRouterTarget
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  provider:
    type: kubevirt
    kubevirt:
      name: %[3]s
      namespace: %[2]s
  params:
    hostname: "%[4]s"
`, name, ns, vmName, hostname)
}

// vrouterTemplateManifest renders a VRouterTemplate whose commands render a
// system host-name from a `hostname` param — the binding-driven counterpart
// to VRouterConfigManifest's direct `commands`, used by the rollout-e2e specs
// (test/e2e/rollout_e2e_test.go) together with vrouterTargetWithParamsManifest
// and vrouterBindingManifest.
func vrouterTemplateManifest(name, ns string) string {
	return fmt.Sprintf(`apiVersion: vrouter.kojuro.date/v1
kind: VRouterTemplate
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  commands: |
    set system host-name '{{ .hostname }}'
`, name, ns)
}

// vrouterBindingManifest renders a VRouterBinding referencing templateName
// (spec.templateRef) and targetNames in order (spec.targetRefs). rollout, if
// non-empty, is a pre-indented YAML fragment starting with "  rollout:\n"
// that is inserted verbatim after targetRefs — letting callers express any of
// the three rollout modes (Disabled, FixedInterval, WaitForApplied) without
// this helper needing mode-specific parameters. An empty rollout omits
// spec.rollout entirely, i.e.
// RolloutModeDisabled (the zero value). See rolloutWaitForAppliedFragment and
// rolloutFixedIntervalFragment for the two thin wrappers rollout-e2e uses.
func vrouterBindingManifest(name, ns, templateName string, targetNames []string, rollout string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "apiVersion: vrouter.kojuro.date/v1\n")
	fmt.Fprintf(&b, "kind: VRouterBinding\n")
	fmt.Fprintf(&b, "metadata:\n  name: %s\n  namespace: %s\n", name, ns)
	fmt.Fprintf(&b, "spec:\n")
	fmt.Fprintf(&b, "  templateRef:\n    name: %s\n", templateName)
	fmt.Fprintf(&b, "  targetRefs:\n")
	for _, t := range targetNames {
		fmt.Fprintf(&b, "    - name: %s\n", t)
	}
	b.WriteString(rollout)
	return b.String()
}

// rolloutWaitForAppliedFragment renders the spec.rollout YAML fragment for
// mode: WaitForApplied, for use with vrouterBindingManifest.
func rolloutWaitForAppliedFragment(pollInterval, waitAfterApplied string) string {
	return fmt.Sprintf("  rollout:\n    mode: WaitForApplied\n    pollInterval: %s\n    waitAfterApplied: %s\n",
		pollInterval, waitAfterApplied)
}

// rolloutFixedIntervalFragment renders the spec.rollout YAML fragment for
// mode: FixedInterval, for use with vrouterBindingManifest.
func rolloutFixedIntervalFragment(waitInterval string) string {
	return fmt.Sprintf("  rollout:\n    mode: FixedInterval\n    waitInterval: %s\n", waitInterval)
}

// VRouterConfigManifest renders a VRouterConfig that sets a deterministic system
// host-name via the commands field (mirroring config/samples). The commands
// block is injected into the provider's internal vbash apply script,
// committed (and saved) in-guest; the resulting live hostname is what the QGA
// check asserts.
//
//nolint:unparam // ns mirrors vrouterTargetManifest's signature
func VRouterConfigManifest(name, ns, targetName, hostname string) string {
	return fmt.Sprintf(`apiVersion: vrouter.kojuro.date/v1
kind: VRouterConfig
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  targetRef:
    name: %[3]s
  commands: |
    set system host-name '%[4]s'
`, name, ns, targetName, hostname)
}

// vrouterFailingConfigManifest renders a VRouterConfig that is accepted by the
// K8s schema/webhook but fails inside the guest, driving the config to
// phase=Failed / Applied=False.
//
// The command assigns an invalid value ('not-an-ip') to eth0's interface address.
// The router's config validator rejects this at SET time — configure mode prints
// "Value validation failed / Set failed" and the `set` returns non-zero. The apply
// script has NO `set -e`, so the script keeps running through to
// `commit`. Crucially, because a preceding `load` already left a committable diff,
// `commit` still exits 0 — the guest exit code MASKS the set-time failure. This
// exit-0-on-set-failure was confirmed empirically by running this exact config
// through the real guest apply path in CI. The operator therefore detects the
// failure by scanning the apply output for the "Set failed" marker and
// reports phase=Failed / Applied=False even though the exit code is 0.
//
// save is false on purpose: it keeps the apply path minimal (no post-commit
// `save` step) so the failure surfaces purely as the "Set failed" marker in the
// configure-mode output that the operator scans for.
func vrouterFailingConfigManifest(name, ns, targetName string) string {
	return fmt.Sprintf(`apiVersion: vrouter.kojuro.date/v1
kind: VRouterConfig
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  targetRef:
    name: %[3]s
  save: false
  commands: |
    set interfaces ethernet eth0 address 'not-an-ip'
`, name, ns, targetName)
}

// ApplyManifest pipes a rendered manifest into `kubectl apply -f -`.
func ApplyManifest(manifest string) error {
	return ApplyManifestTo("", manifest)
}

// ApplyManifestTo is ApplyManifest against the cluster in kubeconfig; an empty
// kubeconfig means the default cluster from KUBECONFIG.
func ApplyManifestTo(kubeconfig, manifest string) error {
	cmd := KubectlCmd(kubeconfig, "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	_, err := utils.Run(cmd)
	return err
}

// KubectlCmd builds a kubectl command for the cluster in kubeconfig. utils.Run
// replaces cmd.Env, so the cluster is passed as a flag, not as KUBECONFIG. An
// empty kubeconfig means the default cluster.
func KubectlCmd(kubeconfig string, args ...string) *exec.Cmd {
	if kubeconfig != "" {
		args = append([]string{"--kubeconfig", kubeconfig}, args...)
	}
	return exec.Command("kubectl", args...)
}

// GetJSONPath reads a jsonpath expression off the named VRouterConfig, failing
// the enclosing Eventually block (via the supplied Gomega) on error.
func GetJSONPath(g Gomega, configName, jsonpath string) string {
	cmd := exec.Command("kubectl", "-n", "default", "get", "vrouterconfig", configName,
		"-o", fmt.Sprintf("jsonpath=%s", jsonpath))
	out, err := utils.Run(cmd)
	g.Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

// GetJSONPathTolerant behaves like GetJSONPath but returns "" instead of
// failing the enclosing Eventually/Consistently block when the named
// VRouterConfig does not exist (yet, or ever) — used by rollout-e2e's
// Consistently windows that sample a downstream target's generated config
// before/while asserting the rollout walk has not written it (the serial
// rollout writes at most one target's VRouterConfig at a time).
// --ignore-not-found makes kubectl exit 0 with empty output for a missing
// object instead of erroring, so a genuine kubectl failure (bad flag,
// unreachable apiserver) still fails the assertion via g.Expect(err).
func GetJSONPathTolerant(g Gomega, configName, jsonpath string) string {
	cmd := exec.Command("kubectl", "-n", "default", "get", "vrouterconfig", configName,
		"--ignore-not-found", "-o", fmt.Sprintf("jsonpath=%s", jsonpath))
	out, err := utils.Run(cmd)
	g.Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

// getBindingField reads a jsonpath expression off the named VRouterBinding,
// failing the enclosing Eventually/Consistently block (via the supplied
// Gomega) on error. Sibling of GetJSONPath, which reads VRouterConfigs.
func getBindingField(g Gomega, name, jsonpath string) string {
	cmd := exec.Command("kubectl", "-n", "default", "get", "vrouterbinding", name,
		"-o", fmt.Sprintf("jsonpath=%s", jsonpath))
	out, err := utils.Run(cmd)
	g.Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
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

// qgaGuestExec runs a command inside the guest via QGA and returns its decoded
// stdout. It mirrors the operator's own runQGA: dispatch guest-exec inside the
// virt-launcher `compute` container with virsh, poll guest-exec-status until the
// process exits, then base64-decode out-data.
//
//nolint:unparam // path kept for other guest commands
func qgaGuestExec(ns, launcher, domain, path string, args ...string) (string, error) {
	return QGAGuestExecOn("", ns, launcher, domain, path, args...)
}

// QGAGuestExecOn is qgaGuestExec against the cluster in kubeconfig; an empty
// kubeconfig means the default cluster.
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
	return utils.Run(cmd)
}
