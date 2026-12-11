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
	"os"
	"os/exec"

	. "github.com/onsi/ginkgo/v2" // nolint:revive,staticcheck
	. "github.com/onsi/gomega"    // nolint:revive,staticcheck
)

var (
	// Optional Environment Variables:
	// - CERT_MANAGER_INSTALL_SKIP=true: Skips CertManager installation during test setup.
	// These variables are useful if CertManager is already installed, avoiding
	// re-installation and conflicts.
	skipCertManagerInstall = os.Getenv("CERT_MANAGER_INSTALL_SKIP") == "true"
	// isCertManagerAlreadyInstalled will be set true when CertManager CRDs be found on the cluster
	isCertManagerAlreadyInstalled = false

	// E2ECluster selects the target cluster flavor and must stay in sync with the
	// Makefile's E2E_CLUSTER variable. The default (empty or "kind") builds and
	// `kind load`s the manager image into a throwaway Kind cluster. Set
	// E2E_CLUSTER=k3s to target a pre-provisioned single-node k3s cluster (e.g.
	// the KubeVirt CI job), in which case the image is imported into the node's
	// containerd instead. Set E2E_CLUSTER=k3d to target a pre-provisioned k3d
	// cluster (the external KubeVirt CI job); the image goes in through
	// `k3d image import`.
	E2ECluster = os.Getenv("E2E_CLUSTER")

	// ProjectImage is the name of the image which will be build and loaded
	// with the code source changes to be tested.
	ProjectImage = "example.com/vrouter-operator:v0.0.1"
)

// SetUpSuite is the BeforeSuite body of every e2e suite: it builds the
// manager image, makes it available to the target cluster and installs
// CertManager unless it is skipped or already present.
func SetUpSuite() {
	By("building the manager(Operator) image")
	cmd := exec.Command("make", "docker-build", fmt.Sprintf("IMG=%s", ProjectImage))
	_, err := Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to build the manager(Operator) image")

	// Make the freshly built image available to the target cluster. Kind loads it
	// directly; a pre-provisioned k3s cluster imports it into the node containerd.
	switch E2ECluster {
	case "k3s":
		By("importing the manager(Operator) image into the k3s node containerd")
		err = LoadImageToK3sContainerd(ProjectImage)
		ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to import the manager(Operator) image into k3s containerd")
	case "k3d":
		By("importing the manager(Operator) image into the k3d cluster")
		err = LoadImageToK3dCluster(ProjectImage)
		ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to import the manager(Operator) image into k3d")
	default:
		By("loading the manager(Operator) image on Kind")
		err = LoadImageToKindClusterWithName(ProjectImage)
		ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to load the manager(Operator) image into Kind")
	}

	// The tests-e2e are intended to run on a temporary cluster that is created and destroyed for testing.
	// To prevent errors when tests run in environments with CertManager already installed,
	// we check for its presence before execution.
	// Setup CertManager before the suite if not skipped and if not already installed
	if !skipCertManagerInstall {
		By("checking if cert manager is installed already")
		isCertManagerAlreadyInstalled = IsCertManagerCRDsInstalled()
		if !isCertManagerAlreadyInstalled {
			_, _ = fmt.Fprintf(GinkgoWriter, "Installing CertManager...\n")
			Expect(InstallCertManager()).To(Succeed(), "Failed to install CertManager")
		} else {
			_, _ = fmt.Fprintf(GinkgoWriter, "WARNING: CertManager is already installed. Skipping installation...\n")
		}
	}
}

// TearDownSuite is the AfterSuite body of every e2e suite: it removes
// CertManager if SetUpSuite installed it.
func TearDownSuite() {
	// Teardown CertManager after the suite if not skipped and if it was not already installed
	if !skipCertManagerInstall && !isCertManagerAlreadyInstalled {
		_, _ = fmt.Fprintf(GinkgoWriter, "Uninstalling CertManager...\n")
		UninstallCertManager()
	}
}
