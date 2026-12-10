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
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	kubevirtv1 "kubevirt.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/tjjh89017/vrouter-operator/internal/provider/kubevirt"
	"github.com/tjjh89017/vrouter-operator/internal/provider/qga"
	"github.com/tjjh89017/vrouter-operator/test/utils"
)

// The KubeVirt provider writes the apply script compressed, in several
// guest-file-write calls when one call cannot carry it, and the guest checks
// its sha256 before it runs it. This suite applies a configuration close to
// the size limit through the operator, checks that the router commits it
// within the apply timeout and that no transfer file stays in the guest. It
// has its own VM, target and config, so it does not depend on the order of
// the other suites. Only the oldest VRouterConfig of a target is applied, so
// the suite keeps its config the only one of its target and waits until the
// API server no longer has it before it ends.
var _ = Describe("KubeVirt large config", Ordered, Label("kubevirt-e2e"), func() {
	const (
		ns         = "default"
		vmName     = "vrouter-e2e-large"
		targetName = "vrouter-e2e-large"
		configName = "vrouter-e2e-large-config"
		// lastGroup names the network group that the configuration ends
		// with; it is found in the saved configuration only if the router
		// loaded the whole configuration.
		lastGroup = "E2E-LAST"
	)
	var launcher, domain string

	BeforeAll(func() {
		if e2eCluster != "k3s" {
			Skip("KubeVirt provider e2e requires E2E_CLUSTER=k3s (real KubeVirt + KVM); skipping on the default Kind suite")
		}
		image := os.Getenv("E2E_ROUTER_CONTAINERDISK")
		if image == "" {
			image = "dozenos-e2e:latest"
		}
		domain = ns + "_" + vmName
		deployOperator()
		launcher = bootRouterVM(ns, vmName, image)
		Expect(applyManifest(vrouterTargetManifest(targetName, ns, vmName))).
			To(Succeed(), "Failed to create the VRouterTarget")
	})

	JustAfterEach(dumpKubeVirtDiagnosticsOnFailure)

	AfterAll(func() {
		if e2eCluster != "k3s" {
			return
		}
		deleteConfigAndWaitGone(ns, configName)
		_, _ = utils.Run(exec.Command("kubectl", "-n", ns, "delete", "vroutertarget", targetName, "--ignore-not-found"))
		_, _ = utils.Run(exec.Command("kubectl", "-n", ns, "delete", "vm", vmName, "--ignore-not-found"))
	})

	It("writes a script in many small chunks through the provider and runs it", func() {
		// The operator writes in one chunk on the local cluster unless the
		// compressed script passes 96 KiB, which a router configuration within
		// the size limit does not. This spec calls the provider directly with
		// the chunk of a remote cluster, so the guest receives many appends
		// on one handle and the start checks the rebuilt script.
		restCfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{}).ClientConfig()
		Expect(err).NotTo(HaveOccurred())
		scheme := runtime.NewScheme()
		Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
		Expect(kubevirtv1.AddToScheme(scheme)).To(Succeed())
		reader, err := client.New(restCfg, client.Options{Scheme: scheme})
		Expect(err).NotTo(HaveOccurred())
		clients, err := kubevirt.LocalClients(reader, restCfg)
		Expect(err).NotTo(HaveOccurred())
		clients.WriteChunk = kubevirt.RemoteWriteChunk
		prov := kubevirt.New(clients, vmName, ns)

		// Host addresses spread over 10.0.0.0/8 compress about six to one,
		// so 80 KB of them need several writes of 4 KiB.
		var hosts strings.Builder
		hosts.WriteString("firewall {\n    group {\n        address-group E2E-CHUNKS {\n")
		for x := uint32(1); hosts.Len() < 80_000; {
			x ^= x << 13
			x ^= x >> 17
			x ^= x << 5
			fmt.Fprintf(&hosts, "            address 10.%d.%d.%d\n", x>>16&255, x>>8&255, x%254+1)
		}
		hosts.WriteString("        }\n    }\n}\n")
		config := withSection(readBaseConfig(launcher, domain), hosts.String())
		commands := "set system host-name 'vre2echunks'"
		script, err := qga.RenderScript(config, commands, false)
		Expect(err).NotTo(HaveOccurred())
		tr, err := qga.NewTransfer("KubeVirt", script)
		Expect(err).NotTo(HaveOccurred())
		writes := len(tr.Chunks(kubevirt.RemoteWriteChunk))
		Expect(writes).To(BeNumerically(">=", 3), "the script must need several writes")

		var pid int64
		Eventually(func(g Gomega) {
			g.Expect(prov.CheckReady(GinkgoT().Context())).To(Succeed())
		}, vmReadyTimeout, 10*time.Second).Should(Succeed())
		start := time.Now()
		pid, err = prov.ExecScript(GinkgoT().Context(), config, commands, false)
		Expect(err).NotTo(HaveOccurred())
		dispatch := time.Since(start)
		Eventually(func(g Gomega) {
			st, err := prov.GetExecStatus(GinkgoT().Context(), pid)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(st.Exited).To(BeTrue())
			g.Expect(st.Succeeded()).To(BeTrue(), "exit %s, stderr %s", st.ExitText(), st.Stderr)
		}, applyTimeout, 2*time.Second).Should(Succeed())
		_, _ = fmt.Fprintf(GinkgoWriter, "chunked transfer: %d bytes of script, %d bytes compressed, "+
			"about %d writes of %d bytes; dispatch took %.2f s, run ended after %.1f s\n",
			len(script), len(tr.Data), writes, kubevirt.RemoteWriteChunk, dispatch.Seconds(), time.Since(start).Seconds())

		out, err := qgaGuestExec(ns, launcher, domain, "/bin/hostname")
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).To(Equal("vre2echunks"))
		out, err = qgaGuestExec(ns, launcher, domain, "/usr/bin/find", "/root", "-maxdepth", "1",
			"-name", qga.ScriptPrefix+"*")
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).To(BeEmpty(), "apply files remain in the guest")
	})

	It("applies a configuration at the size limit and leaves no transfer file", func() {
		config := largeNetworkGroupConfig(readBaseConfig(launcher, domain), scriptOverheadBytes(), lastGroup)
		script, err := qga.RenderScript(config, "", true)
		Expect(err).NotTo(HaveOccurred())
		Expect(len(script)).To(BeNumerically(">", qga.MaxScriptBytes-16384))
		Expect(len(script)).To(BeNumerically("<=", qga.MaxScriptBytes))

		By("checking that no other VRouterConfig exists for the target")
		Expect(configsOfTarget(Default, ns, targetName)).To(BeEmpty())

		By(fmt.Sprintf("creating a VRouterConfig with %d bytes of config", len(config)))
		start := time.Now()
		Expect(createManifest(largeVRouterConfigManifest(configName, ns, targetName, config))).To(Succeed())

		var dispatched, applied time.Duration
		Eventually(func(g Gomega) {
			phase := getJSONPath(g, configName, "{.status.phase}")
			if dispatched == 0 && (phase == "Applying" || phase == "Applied") {
				dispatched = time.Since(start)
			}
			message := getJSONPath(g, configName, "{.status.message}")
			g.Expect(configsOfTarget(g, ns, targetName)).To(Equal([]string{configName}))
			g.Expect(phase).NotTo(Equal("Failed"), "the apply failed: %s", message)
			g.Expect(phase).To(Equal("Applied"))
		}, applyTimeout, time.Second).Should(Succeed())
		applied = time.Since(start)
		_, _ = fmt.Fprintf(GinkgoWriter, "large config: %d bytes of config, %d bytes of script; "+
			"phase Applying seen after %.1f s, Applied after %.1f s\n",
			len(config), len(script), dispatched.Seconds(), applied.Seconds())

		By("checking that the router saved the whole configuration")
		out, err := qgaGuestExec(ns, launcher, domain, "/bin/grep", "-c", "network-group "+lastGroup, "/config/config.boot")
		Expect(err).NotTo(HaveOccurred(), "the saved configuration has no network group %s", lastGroup)
		Expect(strings.TrimSpace(out)).To(Equal("1"))

		By("checking that no script or part file stays in the guest")
		out, err = qgaGuestExec(ns, launcher, domain, "/usr/bin/find", "/root", "-maxdepth", "1",
			"-name", qga.ScriptPrefix+"*")
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).To(BeEmpty(), "apply files remain in the guest")
	})

	It("fails a configuration one byte above the limit with ConfigTooLarge", func() {
		config := strings.Repeat("#", qga.MaxScriptBytes+1-scriptOverheadBytes())
		script, err := qga.RenderScript(config, "", true)
		Expect(err).NotTo(HaveOccurred())
		Expect(script).To(HaveLen(qga.MaxScriptBytes + 1))
		Expect(configsOfTarget(Default, ns, targetName)).To(Equal([]string{configName}))
		Expect(replaceManifest(largeVRouterConfigManifest(configName, ns, targetName, config))).To(Succeed())

		Eventually(func(g Gomega) {
			reason := getJSONPath(g, configName, `{.status.conditions[?(@.type=="Applied")].reason}`)
			g.Expect(reason).To(Equal("ConfigTooLarge"))
			message := getJSONPath(g, configName, "{.status.message}")
			g.Expect(message).To(ContainSubstring(fmt.Sprintf("is %d bytes", qga.MaxScriptBytes+1)))
			g.Expect(message).To(ContainSubstring(fmt.Sprintf("at most %d bytes", qga.MaxScriptBytes)))
			g.Expect(getJSONPath(g, configName, "{.status.phase}")).To(Equal("Failed"))
		}, failTimeout, applyPoll).Should(Succeed())

		By("deleting the config and waiting until the API server no longer has it")
		deleteConfigAndWaitGone(ns, configName)
	})
})

// configsOfTarget returns the names of the VRouterConfigs in ns whose
// targetRef names target.
func configsOfTarget(g Gomega, ns, target string) []string {
	out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "vrouterconfig", "-o",
		`jsonpath={range .items[*]}{.metadata.name}{"\t"}{.spec.targetRef.name}{"\n"}{end}`))
	g.Expect(err).NotTo(HaveOccurred())
	var names []string
	for line := range strings.Lines(out) {
		name, ref, _ := strings.Cut(strings.TrimSpace(line), "\t")
		if ref == target {
			names = append(names, name)
		}
	}
	return names
}

// deleteConfigAndWaitGone deletes the VRouterConfig name and waits until a
// get of it returns NotFound, so that its finalizer has run and a config
// created next for the same target is the oldest one.
func deleteConfigAndWaitGone(ns, name string) {
	_, _ = utils.Run(exec.Command("kubectl", "-n", ns, "delete", "vrouterconfig", name,
		"--ignore-not-found", "--wait=true", "--timeout=120s"))
	Eventually(func(g Gomega) {
		out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "vrouterconfig", name))
		g.Expect(err).To(HaveOccurred(), "VRouterConfig %s/%s still exists", ns, name)
		g.Expect(out).To(ContainSubstring("NotFound"))
	}, 2*time.Minute, 5*time.Second).Should(Succeed())
}

// scriptOverheadBytes returns the bytes that the apply script adds to a
// config with no commands and save on.
func scriptOverheadBytes() int {
	script, err := qga.RenderScript("x", "", true)
	Expect(err).NotTo(HaveOccurred())
	return len(script) - 1
}

// largeNetworkGroupConfig returns base with firewall network groups added,
// so that the rendered script stays just below qga.MaxScriptBytes. Each group
// holds 200 networks, as an address list of a site would; the last group is
// named last.
func largeNetworkGroupConfig(base string, overhead int, last string) string {
	const groupSize = 200
	limit := qga.MaxScriptBytes - overhead - 1024
	var groups strings.Builder
	group := func(name string, first int) string {
		var b strings.Builder
		fmt.Fprintf(&b, "        network-group %s {\n", name)
		for i := first; i < first+groupSize; i++ {
			fmt.Fprintf(&b, "            network 10.%d.%d.0/24\n", i/256%256, i%256)
		}
		b.WriteString("        }\n")
		return b.String()
	}
	const head, foot = "firewall {\n    group {\n", "    }\n}\n"
	tail := group(last, 0)
	for n := 0; ; n++ {
		g := group(fmt.Sprintf("E2E-%04d", n), n*groupSize)
		if len(base)+len(head)+groups.Len()+len(g)+len(tail)+len(foot) > limit {
			break
		}
		groups.WriteString(g)
	}
	return withSection(base, head+groups.String()+tail+foot)
}

// withSection returns base with section added before the version lines at
// the end of a config file, which stay last.
func withSection(base, section string) string {
	if idx := strings.Index(base, "\n//"); idx >= 0 {
		return base[:idx+1] + section + base[idx+1:]
	}
	return base + section
}

// readBaseConfig returns the default configuration of the router in the
// default namespace. The file appears only when the router has mounted its
// system image, which can be after the guest agent connects.
func readBaseConfig(launcher, domain string) string {
	var base string
	Eventually(func(g Gomega) {
		var err error
		base, err = qgaGuestExec("default", launcher, domain, "/bin/cat", "/opt/vyatta/etc/config.boot.default")
		g.Expect(err).NotTo(HaveOccurred())
	}, vmReadyTimeout, 10*time.Second).Should(Succeed())
	return base
}

// largeVRouterConfigManifest renders a VRouterConfig with config as a YAML
// block scalar.
func largeVRouterConfigManifest(name, ns, targetName, config string) string {
	return fmt.Sprintf(`apiVersion: vrouter.kojuro.date/v1
kind: VRouterConfig
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  targetRef:
    name: %[3]s
  config: |-
    %[4]s
`, name, ns, targetName, strings.ReplaceAll(strings.TrimSuffix(config, "\n"), "\n", "\n    "))
}

// createManifest creates the objects of manifest. kubectl apply would store
// the whole object in an annotation, and annotations are limited to 256 KiB.
func createManifest(manifest string) error {
	cmd := exec.Command("kubectl", "create", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	_, err := utils.Run(cmd)
	return err
}

// replaceManifest replaces the objects of manifest, for the same reason.
func replaceManifest(manifest string) error {
	cmd := exec.Command("kubectl", "replace", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	_, err := utils.Run(cmd)
	return err
}
