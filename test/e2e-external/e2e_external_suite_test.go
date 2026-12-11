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
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/tjjh89017/vrouter-operator/test/utils"
)

// TestE2EExternal runs the external KubeVirt e2e suite. It needs two
// pre-provisioned clusters: the operator cluster in KUBECONFIG, which has no
// KubeVirt, and a remote cluster with KubeVirt and the guest VM. The CI job
// sets E2E_CLUSTER=k3d, E2E_REMOTE_KUBECONFIG and E2E_REMOTE_API_SERVER.
// It is a package of its own, so that its run reports every spec of the
// package as run and none as skipped by a label filter.
func TestE2EExternal(t *testing.T) {
	RegisterFailHandler(Fail)
	// The same Eventually defaults as the Manager suite sets for test/e2e.
	// utils.BootRouterVMOn waits for the virt-launcher pod with them.
	SetDefaultEventuallyTimeout(2 * time.Minute)
	SetDefaultEventuallyPollingInterval(time.Second)
	_, _ = fmt.Fprintf(GinkgoWriter, "Starting vrouter-operator external KubeVirt test suite\n")
	RunSpecs(t, "external KubeVirt e2e suite")
}

var _ = BeforeSuite(utils.SetUpSuite)

var _ = AfterSuite(utils.TearDownSuite)
