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

package e2eexternal

import (
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/tjjh89017/vrouter-operator/test/utils"
)

// The external KubeVirt suite needs two clusters. The default cluster
// (KUBECONFIG) runs the operator and has no KubeVirt. The remote cluster runs
// KubeVirt and the guest VM; the operator reaches it only through a
// kubeconfig Secret.
//
//   - E2E_REMOTE_KUBECONFIG: admin kubeconfig file of the remote cluster, used
//     by the test itself.
//   - E2E_REMOTE_API_SERVER: remote API server URL as seen from a pod in the
//     operator cluster. It goes into the kubeconfig Secret.
const (
	// extLocalNS holds the VRouterTargets, VRouterConfigs and Secrets on the
	// operator cluster.
	extLocalNS = "default"
	// extRemoteNS holds the VM and the remote identity on the remote cluster.
	// On the operator cluster only the spec for a target without kubeconfig
	// creates it, so that its target names the coordinates of the remote VM.
	extRemoteNS      = "vrouter-remote"
	extVMName        = "vrouter-e2e-ext"
	extRemoteSA      = "vrouter-remote"
	extKubeconfigKey = "kubeconfig"
)

var _ = Describe("External KubeVirt provider", Ordered, Label("external-kubevirt-e2e"), func() {
	// isolationWindow bounds each Consistently check.
	const isolationWindow = 45 * time.Second

	var (
		remoteKubeconfig string
		remoteServer     string
		launcherPod      string
		qgaDomain        string
		// validKubeconfig holds a token. Never print it.
		validKubeconfig []byte
		remoteCAData    []byte
	)

	remoteKubectl := func(args ...string) *exec.Cmd {
		return utils.KubectlCmd(remoteKubeconfig, args...)
	}

	BeforeAll(func() {
		remoteKubeconfig = os.Getenv("E2E_REMOTE_KUBECONFIG")
		remoteServer = os.Getenv("E2E_REMOTE_API_SERVER")
		if remoteKubeconfig == "" || remoteServer == "" {
			// The k3d job exists only to run this suite, so a missing remote
			// cluster there is a failure, not a skip that leaves CI green.
			if utils.E2ECluster == "k3d" {
				Fail("E2E_CLUSTER=k3d requires E2E_REMOTE_KUBECONFIG and E2E_REMOTE_API_SERVER")
			}
			Skip("external KubeVirt e2e requires E2E_REMOTE_KUBECONFIG and E2E_REMOTE_API_SERVER")
		}

		routerContainerDisk := os.Getenv("E2E_ROUTER_CONTAINERDISK")
		if routerContainerDisk == "" {
			routerContainerDisk = "dozenos-e2e:latest"
		}
		qgaDomain = fmt.Sprintf("%s_%s", extRemoteNS, extVMName)

		By("reading the remote cluster CA from the remote admin kubeconfig")
		var err error
		remoteCAData, err = remoteClusterCA(remoteKubeconfig)
		Expect(err).NotTo(HaveOccurred())

		utils.DeployOperator()

		By("creating the limited remote identity")
		Expect(utils.ApplyManifestTo(remoteKubeconfig, remoteIdentityManifest())).
			To(Succeed(), "Failed to create the remote namespace, ServiceAccount and RBAC")

		By("requesting a token for the remote ServiceAccount")
		token, err := utils.Run(remoteKubectl("-n", extRemoteNS, "create", "token", extRemoteSA, "--duration=2h"))
		Expect(err).NotTo(HaveOccurred(), "Failed to create a token for the remote ServiceAccount")
		validKubeconfig, err = buildRemoteKubeconfig(remoteServer, remoteCAData, &clientcmdapi.AuthInfo{
			Token: strings.TrimSpace(token),
		})
		Expect(err).NotTo(HaveOccurred())

		launcherPod = utils.BootRouterVMOn(remoteKubeconfig, extRemoteNS, extVMName, routerContainerDisk)
	})

	JustAfterEach(func() {
		dumpExternalDiagnosticsOnFailure(remoteKubeconfig)
	})

	AfterAll(func() {
		if remoteKubeconfig == "" || remoteServer == "" {
			return
		}
		By("deleting the remote VirtualMachine and namespace")
		_, _ = utils.Run(remoteKubectl("-n", extRemoteNS, "delete", "vm", extVMName, "--ignore-not-found"))
		_, _ = utils.Run(remoteKubectl("delete", "namespace", extRemoteNS, "--ignore-not-found", "--wait=false"))
	})

	// deleteLocal removes operator-cluster objects created by one spec.
	deleteLocal := func(kind string, names ...string) {
		for _, n := range names {
			_, _ = utils.Run(exec.Command("kubectl", "-n", extLocalNS, "delete", kind, n, "--ignore-not-found"))
		}
	}

	expectGuestHostnameOnRemote := func(hostname string) {
		Eventually(func(g Gomega) {
			out, err := utils.QGAGuestExecOn(remoteKubeconfig, extRemoteNS, launcherPod, qgaDomain, "/bin/hostname")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal(hostname),
				"guest hostname does not reflect the applied config yet")
		}, utils.ApplyTimeout, utils.ApplyPoll).Should(Succeed())
	}

	expectApplied := func(configName string) {
		Eventually(func(g Gomega) {
			generation := utils.GetJSONPath(g, configName, "{.metadata.generation}")
			observedGeneration := utils.GetJSONPath(g, configName, "{.status.observedGeneration}")
			applied := utils.GetJSONPath(g, configName, `{.status.conditions[?(@.type=="Applied")].status}`)
			g.Expect(observedGeneration).To(Equal(generation), "observedGeneration has not caught up")
			g.Expect(applied).To(Equal("True"), "Applied condition is not True yet")
		}, utils.ApplyTimeout, utils.ApplyPoll).Should(Succeed())
	}

	It("runs the manager without KubeVirt CRDs on the operator cluster", func() {
		By("checking that the operator cluster has no VirtualMachineInstance CRD")
		out, err := utils.Run(exec.Command("kubectl", "get", "crd",
			"virtualmachineinstances.kubevirt.io", "--ignore-not-found", "-o", "name"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).To(BeEmpty(), "the operator cluster must not have KubeVirt CRDs")

		By("checking that the controller-manager pod is Ready with zero restarts")
		out, err = utils.Run(exec.Command("kubectl", "-n", utils.OperatorNamespace, "get", "pods",
			"-l", "control-plane=controller-manager",
			"-o", `jsonpath={range .items[*]}{.status.conditions[?(@.type=="Ready")].status}`+
				`{" "}{.status.containerStatuses[*].restartCount}{"\n"}{end}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).To(Equal("True 0"),
			"expected one Ready controller-manager pod with zero restarts")

		By("checking the manager log for the local VMI watch notice")
		Eventually(func(g Gomega) {
			logs, err := utils.Run(exec.Command("kubectl", "-n", utils.OperatorNamespace, "logs",
				"deployment/vrouter-operator-controller-manager", "-c", "manager"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(logs).To(ContainSubstring("the local VMI watch is off"))
		}, time.Minute, 5*time.Second).Should(Succeed())
	})

	It("applies a config to the VM in the remote cluster", func() {
		const (
			secretName = "ext-kubeconfig"
			targetName = "ext-remote"
			configName = "ext-remote-config"
			hostname   = "vre2eext"
		)
		DeferCleanup(func() {
			deleteLocal("vrouterconfig", configName)
			deleteLocal("vroutertarget", targetName)
			deleteLocal("secret", secretName)
		})

		Expect(utils.ApplyManifest(kubeconfigSecretManifest(secretName, validKubeconfig))).
			To(Succeed(), "Failed to create the kubeconfig Secret")
		Expect(utils.ApplyManifest(externalTargetManifest(targetName, extLocalNS, secretName, extKubeconfigKey))).
			To(Succeed(), "Failed to create the VRouterTarget")
		Expect(utils.ApplyManifest(utils.VRouterConfigManifest(configName, extLocalNS, targetName, hostname))).
			To(Succeed(), "Failed to create the VRouterConfig")

		By("waiting for the VRouterTarget to report vmRunning=true")
		Eventually(func(g Gomega) {
			g.Expect(getTargetField(g, targetName, "{.status.vmRunning}")).To(Equal("true"))
		}, 3*time.Minute, 5*time.Second).Should(Succeed())

		By("waiting for the VRouterConfig to be Applied")
		expectApplied(configName)

		By("verifying the host-name in the remote guest via QGA")
		expectGuestHostnameOnRemote(hostname)
	})

	It("does not reach the remote VM from a target without kubeconfig", func() {
		const (
			targetName = "ext-local"
			configName = "ext-local-config"
		)
		inRemoteNS := func(args ...string) *exec.Cmd {
			return exec.Command("kubectl", append([]string{"-n", extRemoteNS}, args...)...)
		}
		DeferCleanup(func() {
			deleteLocal("vroutertarget", targetName)
			_, _ = utils.Run(inRemoteNS("delete", "vrouterconfig", configName, "--ignore-not-found", "--timeout=2m"))
			_, _ = utils.Run(inRemoteNS("delete", "vroutertarget", targetName, "--ignore-not-found", "--timeout=2m"))
			_, _ = utils.Run(exec.Command("kubectl", "delete", "namespace", extRemoteNS, "--ignore-not-found",
				"--timeout=2m"))
		})

		By("checking that the webhook rejects an in-cluster target for the namespace of the remote VM")
		err := utils.ApplyManifest(externalTargetManifest(targetName, extLocalNS, "", ""))
		Expect(err).To(HaveOccurred(), "the webhook accepted an in-cluster target in another namespace")
		Expect(err.Error()).To(ContainSubstring("provider.kubevirt.namespace"))

		By("creating the target in a local namespace named like the namespace of the remote VM")
		_, err = utils.Run(exec.Command("kubectl", "create", "namespace", extRemoteNS))
		Expect(err).NotTo(HaveOccurred(), "Failed to create the local namespace")
		Expect(utils.ApplyManifest(externalTargetManifest(targetName, extRemoteNS, "", ""))).
			To(Succeed(), "Failed to create the VRouterTarget")
		Expect(utils.ApplyManifest(utils.VRouterConfigManifest(configName, extRemoteNS, targetName, "vre2elocal"))).
			To(Succeed(), "Failed to create the VRouterConfig")

		By("checking that neither the target nor the config sees the remote VM")
		field := func(g Gomega, kind, name, jsonpath string) string {
			out, err := utils.Run(inRemoteNS("get", kind, name, "--ignore-not-found",
				"-o", fmt.Sprintf("jsonpath=%s", jsonpath)))
			g.Expect(err).NotTo(HaveOccurred())
			return strings.TrimSpace(out)
		}
		Consistently(func(g Gomega) {
			g.Expect(field(g, "vroutertarget", targetName, "{.status.vmRunning}")).NotTo(Equal("true"))
			g.Expect(field(g, "vrouterconfig", configName, `{.status.conditions[?(@.type=="Applied")].status}`)).
				NotTo(Equal("True"))
		}, isolationWindow, 5*time.Second).Should(Succeed())
	})

	It("rejects a tokenFile kubeconfig and recovers when the Secret is fixed", func() {
		const (
			secretName = "ext-rotate"
			targetName = "ext-rotate"
			configName = "ext-rotate-config"
			hostname   = "vre2erotate"
		)
		DeferCleanup(func() {
			deleteLocal("vrouterconfig", configName)
			deleteLocal("vroutertarget", targetName)
			deleteLocal("secret", secretName)
		})

		rejected, err := buildRemoteKubeconfig(remoteServer, remoteCAData, &clientcmdapi.AuthInfo{
			TokenFile: "/var/run/secrets/kubernetes.io/serviceaccount/token",
		})
		Expect(err).NotTo(HaveOccurred())

		Expect(utils.ApplyManifest(kubeconfigSecretManifest(secretName, rejected))).
			To(Succeed(), "Failed to create the kubeconfig Secret")
		Expect(utils.ApplyManifest(externalTargetManifest(targetName, extLocalNS, secretName, extKubeconfigKey))).
			To(Succeed(), "Failed to create the VRouterTarget")
		Expect(utils.ApplyManifest(utils.VRouterConfigManifest(configName, extLocalNS, targetName, hostname))).
			To(Succeed(), "Failed to create the VRouterConfig")

		By("waiting for the manager to log the tokenFile rejection")
		Eventually(func(g Gomega) {
			logs, err := utils.Run(exec.Command("kubectl", "-n", utils.OperatorNamespace, "logs",
				"deployment/vrouter-operator-controller-manager", "-c", "manager"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(logs).To(ContainSubstring("tokenFile is not allowed: only inline credentials are accepted"))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())

		By("checking that the rejected kubeconfig never applies the config")
		Consistently(func(g Gomega) {
			g.Expect(getTargetField(g, targetName, "{.status.vmRunning}")).NotTo(Equal("true"))
			g.Expect(utils.GetJSONPathTolerant(g, configName, `{.status.conditions[?(@.type=="Applied")].status}`)).
				NotTo(Equal("True"))
		}, 30*time.Second, 5*time.Second).Should(Succeed())

		By("replacing the Secret data with the valid kubeconfig")
		Expect(utils.ApplyManifest(kubeconfigSecretManifest(secretName, validKubeconfig))).
			To(Succeed(), "Failed to update the kubeconfig Secret")

		By("waiting for the VRouterConfig to be Applied")
		expectApplied(configName)

		By("verifying the host-name in the remote guest via QGA")
		expectGuestHostnameOnRemote(hostname)
	})

	// A remote API server that accepts connections and never answers must
	// not hold back a config behind a working server. The silent server is a
	// pod in the operator cluster.
	It("applies a config behind a working server while another remote server does not answer", func() {
		const (
			silentName   = "ext-silent"
			deadSecret   = "ext-silent-kubeconfig"
			deadTarget   = "ext-silent"
			deadConfig   = "ext-silent-config"
			liveSecret   = "ext-live-kubeconfig"
			liveTarget   = "ext-live"
			liveConfig   = "ext-live-config"
			statusPoll   = 2 * time.Second
			reportWithin = 2 * time.Minute
		)
		DeferCleanup(func() {
			deleteLocal("vrouterconfig", deadConfig, liveConfig)
			deleteLocal("vroutertarget", deadTarget, liveTarget)
			deleteLocal("secret", deadSecret, liveSecret)
			deleteLocal("service", silentName)
			deleteLocal("pod", silentName)
		})

		By("starting a server in the operator cluster that accepts connections and never answers")
		Expect(utils.ApplyManifest(silentServerManifest(silentName))).To(Succeed(), "Failed to create the silent server")
		_, err := utils.Run(exec.Command("kubectl", "-n", extLocalNS, "wait", "--for=condition=Ready",
			"pod/"+silentName, "--timeout=3m"))
		Expect(err).NotTo(HaveOccurred(), "the silent server pod is not Ready")

		silentKubeconfig, err := buildRemoteKubeconfig(
			fmt.Sprintf("https://%s.%s.svc:6443", silentName, extLocalNS), remoteCAData,
			&clientcmdapi.AuthInfo{Token: "never-sent"})
		Expect(err).NotTo(HaveOccurred())
		Expect(utils.ApplyManifest(kubeconfigSecretManifest(deadSecret, silentKubeconfig))).To(Succeed())
		Expect(utils.ApplyManifest(kubeconfigSecretManifest(liveSecret, validKubeconfig))).To(Succeed())
		Expect(utils.ApplyManifest(externalTargetManifest(deadTarget, extLocalNS, deadSecret, extKubeconfigKey))).
			To(Succeed())
		Expect(utils.ApplyManifest(externalTargetManifest(liveTarget, extLocalNS, liveSecret, extKubeconfigKey))).
			To(Succeed())

		By("creating the config behind the silent server first, then the config behind the working server")
		Expect(utils.ApplyManifest(utils.VRouterConfigManifest(deadConfig, extLocalNS, deadTarget, "vre2esilent"))).
			To(Succeed())
		Expect(utils.ApplyManifest(utils.VRouterConfigManifest(liveConfig, extLocalNS, liveTarget, "vre2elive"))).
			To(Succeed())
		created := time.Now()

		By("waiting for the config behind the silent server to report EndpointUnreachable")
		Eventually(func(g Gomega) {
			g.Expect(utils.GetJSONPathTolerant(g, deadConfig, `{.status.conditions[?(@.type=="Applied")].reason}`)).
				To(Equal("EndpointUnreachable"))
			g.Expect(utils.GetJSONPathTolerant(g, deadConfig, `{.status.phase}`)).To(Equal("Pending"))
		}, reportWithin, statusPoll).Should(Succeed())
		_, _ = fmt.Fprintf(GinkgoWriter, "silent server reported as EndpointUnreachable %s after the configs were created\n",
			time.Since(created).Round(time.Second))
		_, _ = fmt.Fprintf(GinkgoWriter, "report: %s\n", utils.GetJSONPathTolerant(Default, deadConfig, `{.status.message}`))
		printOperatorLines(silentName)

		By("waiting for the config behind the working server to be Applied")
		Eventually(func(g Gomega) {
			g.Expect(utils.GetJSONPath(g, liveConfig, `{.status.conditions[?(@.type=="Applied")].status}`)).To(Equal("True"))
		}, 2*time.Minute, statusPoll).Should(Succeed())
		_, _ = fmt.Fprintf(GinkgoWriter, "config behind the working server Applied %s after the configs were created\n",
			time.Since(created).Round(time.Second))
		Expect(utils.GetJSONPathTolerant(Default, deadConfig, `{.status.phase}`)).NotTo(Equal("Failed"))

		By("pointing the Secret of the silent target at the working server")
		Expect(utils.ApplyManifest(kubeconfigSecretManifest(deadSecret, validKubeconfig))).To(Succeed())
		switched := time.Now()
		Eventually(func(g Gomega) {
			g.Expect(utils.GetJSONPath(g, deadConfig, `{.status.conditions[?(@.type=="Applied")].status}`)).To(Equal("True"))
		}, 3*time.Minute, statusPoll).Should(Succeed())
		_, _ = fmt.Fprintf(GinkgoWriter, "config of the former silent target Applied %s after the Secret change\n",
			time.Since(switched).Round(time.Second))
		printOperatorLines(silentName)
	})

	It("rejects a target with an empty kubeconfig Secret key at admission", func() {
		const targetName = "ext-empty-key"
		DeferCleanup(func() { deleteLocal("vroutertarget", targetName) })

		err := utils.ApplyManifest(externalTargetManifest(targetName, extLocalNS, "ext-kubeconfig", ""))
		Expect(err).To(HaveOccurred(), "the webhook accepted an empty secretRef.key")
		Expect(err.Error()).To(ContainSubstring("provider.kubevirt.kubeconfig.secretRef.key must be set"))
	})

	// A reboot from inside the guest keeps the VMI and its virt-launcher pod,
	// so vmRunning never changes and only the boot ID poll can see it. With
	// save: false the guest boots with the host-name an earlier spec saved,
	// so the host-name of this config is back only if the operator applied
	// the config again.
	It("applies a save: false config again after the remote guest reboots", func() {
		const (
			secretName = "ext-reboot"
			targetName = "ext-reboot"
			configName = "ext-reboot-config"
			hostname   = "vre2ereboot"
		)
		DeferCleanup(func() {
			deleteLocal("vrouterconfig", configName)
			deleteLocal("vroutertarget", targetName)
			deleteLocal("secret", secretName)
		})

		Expect(utils.ApplyManifest(kubeconfigSecretManifest(secretName, validKubeconfig))).
			To(Succeed(), "Failed to create the kubeconfig Secret")
		Expect(utils.ApplyManifest(externalTargetManifest(targetName, extLocalNS, secretName, extKubeconfigKey))).
			To(Succeed(), "Failed to create the VRouterTarget")
		Expect(utils.ApplyManifest(unsavedConfigManifest(configName, targetName, hostname))).
			To(Succeed(), "Failed to create the VRouterConfig")

		By("waiting for the VRouterConfig to be Applied")
		expectApplied(configName)
		expectGuestHostnameOnRemote(hostname)

		By("waiting for the VRouterTarget to record the guest boot ID")
		var bootBefore string
		Eventually(func(g Gomega) {
			bootBefore = getTargetField(g, targetName, "{.status.bootID}")
			g.Expect(bootBefore).NotTo(BeEmpty(), "status.bootID is not recorded yet")
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
		Expect(getTargetField(Default, targetName, "{.status.lastRebootTime}")).To(BeEmpty(),
			"the first boot ID must not count as a reboot")
		appliedBefore := appliedTransitionTime(Default, configName)
		vmiUID, err := utils.Run(remoteKubectl("-n", extRemoteNS, "get", "vmi", extVMName,
			"-o", "jsonpath={.metadata.uid}"))
		Expect(err).NotTo(HaveOccurred())

		By("rebooting the guest from inside through the guest agent")
		_, err = utils.VirshQGAOn(remoteKubeconfig, extRemoteNS, launcherPod, qgaDomain,
			`{"execute":"guest-exec","arguments":{"path":"/usr/bin/systemctl","arg":["reboot"]}}`)
		Expect(err).NotTo(HaveOccurred(), "Failed to start the guest reboot")

		By("waiting for a new boot ID and a lastRebootTime on the VRouterTarget")
		Eventually(func(g Gomega) {
			g.Expect(getTargetField(g, targetName, "{.status.bootID}")).NotTo(Equal(bootBefore),
				"the target has not seen the new boot yet")
			g.Expect(getTargetField(g, targetName, "{.status.lastRebootTime}")).NotTo(BeEmpty())
		}, utils.ApplyTimeout, 5*time.Second).Should(Succeed())

		By("waiting for the VRouterConfig to be applied again")
		Eventually(func(g Gomega) {
			g.Expect(utils.GetJSONPath(g, configName, `{.status.conditions[?(@.type=="Applied")].status}`)).
				To(Equal("True"))
			g.Expect(appliedTransitionTime(g, configName).After(appliedBefore)).To(BeTrue(),
				"the Applied condition did not change after the reboot")
		}, utils.ApplyTimeout, 5*time.Second).Should(Succeed())

		vmiUIDAfter, err := utils.Run(remoteKubectl("-n", extRemoteNS, "get", "vmi", extVMName,
			"-o", "jsonpath={.metadata.uid}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(vmiUIDAfter).To(Equal(vmiUID),
			"KubeVirt replaced the VMI on the guest reboot, so this spec no longer proves the case "+
				"it exists for (same VMI and pod, new boot, no change of vmRunning); check the VM's "+
				"rebootPolicy and the KubeVirt version")

		By("verifying the host-name of the config in the rebooted guest")
		expectGuestHostnameOnRemote(hostname)
	})
})

// printOperatorLines writes the operator log lines that contain match to
// the GinkgoWriter, at most 40, so the timing of an endpoint outage can be
// read from a passing run.
func printOperatorLines(match string) {
	out, err := utils.Run(exec.Command("kubectl", "-n", utils.OperatorNamespace, "logs",
		"deployment/vrouter-operator-controller-manager", "--since=10m"))
	if err != nil {
		_, _ = fmt.Fprintf(GinkgoWriter, "operator logs: %v\n", err)
		return
	}
	shown := 0
	for line := range strings.SplitSeq(out, "\n") {
		if strings.Contains(line, match) && shown < 40 {
			_, _ = fmt.Fprintf(GinkgoWriter, "operator: %s\n", line)
			shown++
		}
	}
}

// silentServerManifest renders a pod and a Service in extLocalNS. The pod
// accepts TCP connections on port 6443, keeps them open and never sends a
// byte, like an API server whose host hangs. It stops at once on delete.
func silentServerManifest(name string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %[1]s
  namespace: %[2]s
  labels:
    app: %[1]s
spec:
  terminationGracePeriodSeconds: 0
  containers:
    - name: silent
      image: python:3.13-alpine
      command: ["python3", "-u", "-c"]
      args:
        - |
          import socket
          s = socket.socket()
          s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
          s.bind(("", 6443))
          s.listen(128)
          held = []
          while True:
              held.append(s.accept()[0])
      ports:
        - containerPort: 6443
      readinessProbe:
        tcpSocket:
          port: 6443
        periodSeconds: 2
---
apiVersion: v1
kind: Service
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  selector:
    app: %[1]s
  ports:
    - port: 6443
      targetPort: 6443
`, name, extLocalNS)
}

// unsavedConfigManifest renders a VRouterConfig in extLocalNS with save:
// false that sets the host-name.
func unsavedConfigManifest(name, targetName, hostname string) string {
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
    set system host-name '%[4]s'
`, name, extLocalNS, targetName, hostname)
}

// appliedTransitionTime returns the lastTransitionTime of the Applied
// condition of the named VRouterConfig.
func appliedTransitionTime(g Gomega, configName string) time.Time {
	ts := utils.GetJSONPath(g, configName, `{.status.conditions[?(@.type=="Applied")].lastTransitionTime}`)
	parsed, err := time.Parse(time.RFC3339, ts)
	g.Expect(err).NotTo(HaveOccurred(), "Applied condition has no lastTransitionTime")
	return parsed
}

// remoteClusterCA returns the certificate-authority-data of the current
// context's cluster in the kubeconfig file at path.
func remoteClusterCA(path string) ([]byte, error) {
	cfg, err := clientcmd.LoadFromFile(path)
	if err != nil {
		return nil, fmt.Errorf("load remote kubeconfig: %w", err)
	}
	kctx, ok := cfg.Contexts[cfg.CurrentContext]
	if !ok {
		return nil, fmt.Errorf("remote kubeconfig current-context %q not found", cfg.CurrentContext)
	}
	cluster, ok := cfg.Clusters[kctx.Cluster]
	if !ok || len(cluster.CertificateAuthorityData) == 0 {
		return nil, fmt.Errorf("remote kubeconfig cluster %q has no certificate-authority-data", kctx.Cluster)
	}
	return cluster.CertificateAuthorityData, nil
}

// buildRemoteKubeconfig returns a kubeconfig with one context, one cluster
// (server and inline CA data) and the given user.
func buildRemoteKubeconfig(server string, caData []byte, user *clientcmdapi.AuthInfo) ([]byte, error) {
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["remote"] = &clientcmdapi.Cluster{Server: server, CertificateAuthorityData: caData}
	cfg.AuthInfos["vrouter-remote"] = user
	cfg.Contexts["remote"] = &clientcmdapi.Context{Cluster: "remote", AuthInfo: "vrouter-remote"}
	cfg.CurrentContext = "remote"
	return clientcmd.Write(*cfg)
}

// remoteIdentityManifest renders the remote namespace, a ServiceAccount and a
// Role with only the permissions the KubeVirt provider needs.
func remoteIdentityManifest() string {
	return fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata:
  name: %[1]s
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: %[2]s
  namespace: %[1]s
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: %[2]s
  namespace: %[1]s
rules:
  - apiGroups: ["kubevirt.io"]
    resources: ["virtualmachineinstances"]
    verbs: ["get"]
  - apiGroups: [""]
    resources: ["pods"]
    verbs: ["list"]
  - apiGroups: [""]
    resources: ["pods/exec"]
    verbs: ["get", "create"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: %[2]s
  namespace: %[1]s
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: %[2]s
subjects:
  - kind: ServiceAccount
    name: %[2]s
    namespace: %[1]s
`, extRemoteNS, extRemoteSA)
}

// kubeconfigSecretManifest renders an Opaque Secret in extLocalNS that holds
// kubeconfig under extKubeconfigKey. The manifest holds credentials; do not
// log it.
func kubeconfigSecretManifest(name string, kubeconfig []byte) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: %[1]s
  namespace: %[2]s
type: Opaque
data:
  %[3]s: %[4]s
`, name, extLocalNS, extKubeconfigKey, base64.StdEncoding.EncodeToString(kubeconfig))
}

// externalTargetManifest renders a KubeVirt VRouterTarget in namespace for
// VM extVMName in extRemoteNS. A non-empty secretName adds
// kubeconfig.secretRef with key.
func externalTargetManifest(name, namespace, secretName, key string) string {
	kubeconfig := ""
	if secretName != "" {
		kubeconfig = fmt.Sprintf(`
      kubeconfig:
        secretRef:
          name: %s
          key: %q`, secretName, key)
	}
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
      namespace: %[4]s%[5]s
`, name, namespace, extVMName, extRemoteNS, kubeconfig)
}

// getTargetField reads a jsonpath expression off the named VRouterTarget in
// extLocalNS.
func getTargetField(g Gomega, name, jsonpath string) string {
	out, err := utils.Run(exec.Command("kubectl", "-n", extLocalNS, "get", "vroutertarget", name,
		"-o", fmt.Sprintf("jsonpath=%s", jsonpath)))
	g.Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

// dumpExternalDiagnosticsOnFailure writes the state of both clusters to the
// GinkgoWriter when the current spec failed. It prints no Secret data.
func dumpExternalDiagnosticsOnFailure(remoteKubeconfig string) {
	if remoteKubeconfig == "" || !CurrentSpecReport().Failed() {
		return
	}
	By("collecting external KubeVirt diagnostics for the failed spec")
	_, _ = fmt.Fprintf(GinkgoWriter, "===== operator cluster =====\n")
	utils.DumpKubectl("get", "vroutertargets,vrouterconfigs", "-A", "-o", "yaml")
	utils.DumpKubectl("get", "secrets", "-n", "default")
	utils.DumpKubectl("get", "pods", "-A", "-o", "wide")
	utils.DumpKubectl("-n", utils.OperatorNamespace, "logs", "deployment/vrouter-operator-controller-manager",
		"--all-containers", "--tail=300")
	utils.DumpKubectl("get", "events", "-A", "--sort-by=.lastTimestamp")

	_, _ = fmt.Fprintf(GinkgoWriter, "===== remote cluster =====\n")
	r := func(args ...string) {
		utils.DumpKubectl(append([]string{"--kubeconfig", remoteKubeconfig}, args...)...)
	}
	r("get", "vm,vmi", "-A", "-o", "wide")
	r("-n", extRemoteNS, "describe", "vmi")
	r("-n", extRemoteNS, "logs", "-l", "kubevirt.io=virt-launcher", "--all-containers", "--tail=200")
	r("-n", "kubevirt", "logs", "-l", "kubevirt.io=virt-handler", "--all-containers", "--tail=100")
	r("-n", extRemoteNS, "get", "serviceaccount,role,rolebinding", "-o", "yaml")
	as := fmt.Sprintf("--as=system:serviceaccount:%s:%s", extRemoteNS, extRemoteSA)
	r("-n", extRemoteNS, "auth", "can-i", "get", "virtualmachineinstances.kubevirt.io", as)
	r("-n", extRemoteNS, "auth", "can-i", "list", "pods", as)
	r("-n", extRemoteNS, "auth", "can-i", "create", "pods/exec", as)
	r("-n", extRemoteNS, "auth", "can-i", "get", "pods/exec", as)
	r("get", "events", "-A", "--sort-by=.lastTimestamp")
}
