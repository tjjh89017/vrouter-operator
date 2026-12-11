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
	"fmt"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2" // nolint:revive,staticcheck
	. "github.com/onsi/gomega"    // nolint:revive,staticcheck
)

// OperatorNamespace where the project is deployed in
const OperatorNamespace = "vrouter-operator-system"

// DeployOperator installs the CRDs and deploys the controller-manager, then
// waits for its Deployment to report condition=Available. Shared by the
// BeforeAll of every KubeVirt e2e suite: each suite is designed to run
// standalone, so each deploys the operator itself rather than depending on the
// Kind-oriented "Manager" suite's ordering. make install / make deploy are
// idempotent `kubectl apply`s (make deploy also creates the operator
// namespace), so calling this from more than one suite in the same run is
// safe.
func DeployOperator() {
	By("installing CRDs")
	_, err := Run(exec.Command("make", "install"))
	Expect(err).NotTo(HaveOccurred(), "Failed to install CRDs")

	By("deploying the controller-manager")
	_, err = Run(exec.Command("make", "deploy", fmt.Sprintf("IMG=%s", ProjectImage)))
	Expect(err).NotTo(HaveOccurred(), "Failed to deploy the controller-manager")

	By("waiting for the controller-manager deployment to be Available")
	Eventually(func(g Gomega) {
		cmd := exec.Command("kubectl", "wait",
			"deployment.apps/vrouter-operator-controller-manager",
			"--for", "condition=Available",
			"--namespace", OperatorNamespace,
			"--timeout", "60s",
		)
		_, err := Run(cmd)
		g.Expect(err).NotTo(HaveOccurred())
	}, 5*time.Minute, 10*time.Second).Should(Succeed())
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
	_, err := Run(cmd)
	return err
}

// KubectlCmd builds a kubectl command for the cluster in kubeconfig. Run sets
// cmd.Env to the environment of the test process and drops an environment
// set on cmd, so the cluster is passed as the --kubeconfig flag, not as
// KUBECONFIG. An empty kubeconfig means the cluster of the environment.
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
	out, err := Run(cmd)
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
	out, err := Run(cmd)
	g.Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

// DumpKubectl runs kubectl with args and writes its output, or its error, to the
// GinkgoWriter.
func DumpKubectl(args ...string) {
	out, err := Run(exec.Command("kubectl", args...))
	_, _ = fmt.Fprintf(GinkgoWriter, "----- kubectl %s -----\n", strings.Join(args, " "))
	if err != nil {
		_, _ = fmt.Fprintf(GinkgoWriter, "command failed: %v\n", err)
		return
	}
	_, _ = fmt.Fprintf(GinkgoWriter, "%s\n", out)
}

// VRouterConfigManifest renders a VRouterConfig that sets a deterministic system
// host-name via the commands field (mirroring config/samples). The commands
// block is injected into the provider's internal vbash apply script,
// committed (and saved) in-guest; the resulting live hostname is what the QGA
// check asserts.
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
