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
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apimeta "k8s.io/apimachinery/pkg/api/meta"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	"github.com/tjjh89017/vrouter-operator/test/utils"
)

const (
	// guestApplyLockPath is the lock file that the apply script locks with
	// flock -n; a run that finds it locked exits busy and loads nothing.
	guestApplyLockPath = "/run/vrouter-apply.lock"

	// guestLockHold is how long the test holder keeps the apply lock. It
	// covers the dispatch of the new generation, the first busy result and a
	// second observation busyObservationGap later, with room for a slow
	// guest-agent round trip, and stays short for CI.
	guestLockHold = 45 * time.Second
	// busyObservationGap separates the two observations of the busy state.
	// The controller dispatches a busy config again soon after its retry
	// interval has passed, so this gap spans at least one more busy run.
	busyObservationGap = 10 * time.Second
	// controllerRetryInterval is the retry interval of the controller: the
	// least time from a busy result to the next dispatch of the same config.
	controllerRetryInterval = 3 * time.Second
	// busyPoll is the poll interval while the lock is held. A busy result
	// lasts only until the next dispatch, so the poll is short.
	busyPoll = time.Second

	// busyLogMessage is the controller log line of each dispatch that found
	// the router busy.
	busyLogMessage = "another apply run holds the router, dispatching again later"
)

// busyRouterGuest addresses the test VM through its guest agent and names the
// VRouterTarget that points at it.
type busyRouterGuest struct {
	ns       string
	target   string
	vmName   string
	launcher string
	domain   string
}

// checkApplyRetriedWhileGuestLocked proves on the real router image that an
// apply that finds the guest lock held exits busy, that the controller keeps
// the config Pending and dispatches it again, and that the config is applied
// without any user action once the lock is free.
//
// The test holds the lock itself with flock in the guest, so the overlap does
// not depend on the timing of two apply runs. The spec uses one VRouterConfig
// for the target and deletes it at the end, so the next spec finds the target
// without a config.
func checkApplyRetriedWhileGuestLocked(guest busyRouterGuest) {
	const (
		configName  = "vrouter-e2e-kubevirt-busy"
		oldHostname = "vre2ebusyold"
		newHostname = "vre2ebusynew"
	)

	// Only the oldest VRouterConfig of a target is applied. A config of
	// another spec that still exists would block this one, so the spec
	// starts only when it is the single config of the target.
	By("verifying that no other VRouterConfig points at the target")
	Expect(configsOfTarget(guest.ns, guest.target)).To(BeEmpty(),
		"another VRouterConfig of the target would block the config of this spec")

	By("creating the VRouterTarget and a VRouterConfig, and waiting for the first apply")
	Expect(utils.ApplyManifest(vrouterTargetManifest(guest.target, guest.ns, guest.vmName))).
		To(Succeed(), "Failed to create the VRouterTarget")
	Expect(utils.ApplyManifest(utils.VRouterConfigManifest(configName, guest.ns, guest.target, oldHostname))).
		To(Succeed(), "Failed to create the VRouterConfig")
	// The config is older than the config of the next spec. If it still
	// existed, it would block that config, so the cleanup waits until the
	// API server no longer has it.
	DeferCleanup(func() {
		By("deleting the VRouterConfig of the busy-router spec and waiting until it is gone")
		_, err := utils.Run(exec.Command("kubectl", "-n", guest.ns,
			"delete", "vrouterconfig", configName, "--ignore-not-found", "--wait=true", "--timeout=2m"))
		Expect(err).NotTo(HaveOccurred(), "delete the VRouterConfig")
		Eventually(func(g Gomega) {
			g.Expect(configsOfTarget(guest.ns, guest.target)).To(BeEmpty(), "a VRouterConfig of the target remains")
		}, 2*time.Minute, 2*time.Second).Should(Succeed())
	})
	waitConfigApplied(guest, configName, oldHostname)

	watch := startPhaseWatch(guest.ns, configName)
	DeferCleanup(watch.stop)

	holder := startGuestLockHolder(guest)
	DeferCleanup(holder.release)
	// Registered last so that it runs first, while the holder and the
	// config still exist.
	DeferCleanup(func() {
		if CurrentSpecReport().Failed() {
			dumpBusyRouterDiagnostics(guest, configName, watch)
		}
	})

	By("changing the host-name so that a new generation is dispatched while the lock is held")
	Expect(utils.ApplyManifest(utils.VRouterConfigManifest(configName, guest.ns, guest.target, newHostname))).
		To(Succeed(), "Failed to update the VRouterConfig")
	var generation int64
	Eventually(func(g Gomega) {
		generation = readConfig(g, guest.ns, configName).Generation
		g.Expect(generation).To(BeNumerically(">", 1), "the update did not create a new generation")
	}).Should(Succeed())

	busySince := observeApplyDeferred(guest, configName, generation, oldHostname, watch, holder)

	By("waiting for the holder to end by itself, so that nothing but the controller retry applies the config")
	Eventually(func(g Gomega) {
		g.Expect(holder.exited(g)).To(BeTrue(), "the lock holder still runs")
	}, guestLockHold+time.Minute, 2*time.Second).Should(Succeed())

	By("waiting for the new generation to be applied without any user action")
	Eventually(func(g Gomega) {
		cfg := readConfig(g, guest.ns, configName)
		diag := configStatusText(cfg)
		g.Expect(cfg.Status.ObservedGeneration).To(Equal(generation), "observedGeneration; %s", diag)
		g.Expect(cfg.Status.Phase).To(Equal(vrouterv1.PhaseApplied), "phase; %s", diag)
		g.Expect(apimeta.IsStatusConditionTrue(cfg.Status.Conditions, vrouterv1.ConditionApplied)).
			To(BeTrue(), "Applied condition; %s", diag)
		g.Expect(apimeta.FindStatusCondition(cfg.Status.Conditions, vrouterv1.ConditionApplyDeferred)).
			To(BeNil(), "the ApplyDeferred condition remains; %s", diag)
	}, utils.ApplyTimeout, 2*time.Second).Should(Succeed())
	_, _ = fmt.Fprintf(GinkgoWriter, "applied generation %d after the router was busy since %s\n",
		generation, busySince.UTC().Format(time.RFC3339))

	By("verifying the new host-name in the guest")
	Eventually(func(g Gomega) {
		g.Expect(guestHostname(g, guest)).To(Equal(newHostname))
	}, time.Minute, 2*time.Second).Should(Succeed())

	By("verifying that no apply script file remains and that the lock file is mode 600, owned by root")
	out, err := qgaGuestExec(guest.ns, guest.launcher, guest.domain, "/usr/bin/find",
		"/root", "/tmp", "-maxdepth", "1", "-name", "vrouter-apply*.sh")
	Expect(err).NotTo(HaveOccurred())
	Expect(strings.TrimSpace(out)).To(BeEmpty(), "apply script files remain in the guest")
	out, err = qgaGuestExec(guest.ns, guest.launcher, guest.domain, "/usr/bin/stat", "-c", "%a %U", guestApplyLockPath)
	Expect(err).NotTo(HaveOccurred())
	Expect(strings.TrimSpace(out)).To(Equal("600 root"), "mode and owner of the lock file")

	By("verifying that the phase was never Failed during the spec")
	watch.stop()
	Expect(watch.sawFailed()).To(BeFalse(), "phase history: %s", watch.history())
}

// observeApplyDeferred asserts the busy state of generation while the test holder
// keeps the lock, and returns the time since when the router is busy.
func observeApplyDeferred(guest busyRouterGuest, configName string, generation int64, oldHostname string,
	watch *phaseWatch, holder *guestLockHolder) time.Time {
	By("waiting for the dispatch to find the router busy: Applied=False/ApplyBusy and ApplyDeferred=True")
	var first time.Time
	Eventually(func(g Gomega) {
		first = expectApplyDeferred(g, guest.ns, configName, generation)
	}, 30*time.Second, busyPoll).Should(Succeed())
	// The window starts before the first log read and ends after the second,
	// so every counted log line falls inside it.
	firstAt := time.Now()
	firstRetries := countBusyLogLines(configName)

	By("verifying that the guest keeps the old host-name and the phase never becomes Failed while the lock is held")
	Consistently(func(g Gomega) {
		g.Expect(watch.sawFailed()).To(BeFalse(), "phase history: %s", watch.history())
		g.Expect(guestHostname(g, guest)).To(Equal(oldHostname), "the guest applied the config while the lock was held")
		cfg := readConfig(g, guest.ns, configName)
		if busy := apimeta.FindStatusCondition(cfg.Status.Conditions, vrouterv1.ConditionApplyDeferred); busy != nil {
			g.Expect(busy.LastTransitionTime.Time).To(BeTemporally("==", first),
				"the busy-since time moved; %s", configStatusText(cfg))
		}
	}, busyObservationGap, 2*time.Second).Should(Succeed())

	By("observing the busy state again, more than one retry later, with the same busy-since time")
	Eventually(func(g Gomega) {
		since := expectApplyDeferred(g, guest.ns, configName, generation)
		g.Expect(since).To(BeTemporally("==", first), "the busy-since time moved")
	}, 15*time.Second, busyPoll).Should(Succeed())
	Expect(time.Since(firstAt)).To(BeNumerically(">=", busyObservationGap))
	retries := countBusyLogLines(configName) - firstRetries
	window := time.Since(firstAt)
	_, _ = fmt.Fprintf(GinkgoWriter, "busy since %s; %d busy dispatches between two observations %s apart\n",
		first.UTC().Format(time.RFC3339), retries, window.Round(time.Millisecond))
	// A retry comes one retry interval after a busy result, plus the time of
	// a dispatch and its busy poll, which is under a second on a fast runner
	// and can be several seconds on a slow one. A window of at least
	// busyObservationGap therefore holds at least one busy dispatch; none
	// means that the controller stopped retrying.
	Expect(retries).To(BeNumerically(">=", 1),
		"the controller logged no busy dispatch in %s; it stopped retrying", window)
	// Busy dispatches of one config are at least controllerRetryInterval
	// apart, so the window holds at most one more than the number of whole
	// intervals in it.
	maxRetries := int(window/controllerRetryInterval) + 1
	Expect(retries).To(BeNumerically("<=", maxRetries),
		"the controller logged %d busy dispatches in %s, more than %d: "+
			"it dispatched again before its %s retry interval ended",
		retries, window, maxRetries, controllerRetryInterval)

	By("verifying that the holder still held the lock at the second observation")
	Expect(holder.exited(Default)).To(BeFalse(),
		"the lock holder ended before the second observation; raise guestLockHold")
	Expect(guestLockHeld(Default, guest)).To(BeTrue(), "the apply lock is free before the holder ended")
	return first
}

// expectApplyDeferred asserts one read of the config: generation was dispatched
// and found the router busy. It returns the ApplyDeferred lastTransitionTime.
func expectApplyDeferred(g Gomega, ns, configName string, generation int64) time.Time {
	cfg := readConfig(g, ns, configName)
	diag := configStatusText(cfg)
	g.Expect(cfg.Status.Phase).NotTo(Equal(vrouterv1.PhaseFailed), "phase; %s", diag)
	g.Expect(cfg.Status.ObservedGeneration).To(Equal(generation), "observedGeneration; %s", diag)
	applied := apimeta.FindStatusCondition(cfg.Status.Conditions, vrouterv1.ConditionApplied)
	g.Expect(applied).NotTo(BeNil(), "no Applied condition; %s", diag)
	g.Expect(applied.Status).To(BeEquivalentTo("False"), "Applied status; %s", diag)
	g.Expect(applied.Reason).To(Equal("ApplyBusy"), "Applied reason; %s", diag)
	busy := apimeta.FindStatusCondition(cfg.Status.Conditions, vrouterv1.ConditionApplyDeferred)
	g.Expect(busy).NotTo(BeNil(), "no ApplyDeferred condition; %s", diag)
	g.Expect(busy.Status).To(BeEquivalentTo("True"), "ApplyDeferred status; %s", diag)
	g.Expect(cfg.Status.Message).To(HavePrefix("another apply run has held the router since "), diag)
	g.Expect(cfg.Status.ExecPID).To(BeZero(), "execPID of a busy result; %s", diag)
	return busy.LastTransitionTime.Time
}

// waitConfigApplied waits until the current generation of the config is
// applied and the guest shows hostname.
func waitConfigApplied(guest busyRouterGuest, configName, hostname string) {
	Eventually(func(g Gomega) {
		cfg := readConfig(g, guest.ns, configName)
		diag := configStatusText(cfg)
		g.Expect(cfg.Status.ObservedGeneration).To(Equal(cfg.Generation), "observedGeneration; %s", diag)
		g.Expect(apimeta.IsStatusConditionTrue(cfg.Status.Conditions, vrouterv1.ConditionApplied)).
			To(BeTrue(), "Applied condition; %s", diag)
		g.Expect(guestHostname(g, guest)).To(Equal(hostname))
	}, utils.ApplyTimeout, 2*time.Second).Should(Succeed())
}

// readConfig reads the VRouterConfig in one call, so that every field of one
// poll comes from the same version of the object.
func readConfig(g Gomega, ns, name string) *vrouterv1.VRouterConfig {
	out, err := exec.Command("kubectl", "-n", ns, "get", "vrouterconfig", name, "-o", "json").Output()
	g.Expect(err).NotTo(HaveOccurred(), "get vrouterconfig %s", name)
	cfg := &vrouterv1.VRouterConfig{}
	g.Expect(json.Unmarshal(out, cfg)).To(Succeed())
	return cfg
}

// configsOfTarget returns the names of the VRouterConfigs in ns whose
// spec.targetRef names target, including configs that are being deleted.
func configsOfTarget(ns, target string) []string {
	out, err := exec.Command("kubectl", "-n", ns, "get", "vrouterconfig", "-o", "json").Output()
	Expect(err).NotTo(HaveOccurred(), "list the VRouterConfigs")
	list := &vrouterv1.VRouterConfigList{}
	Expect(json.Unmarshal(out, list)).To(Succeed())
	var names []string
	for _, cfg := range list.Items {
		if cfg.Spec.TargetRef.Name == target {
			names = append(names, cfg.Name)
		}
	}
	return names
}

// configStatusText renders the generation and status of the config for a
// failure message.
func configStatusText(cfg *vrouterv1.VRouterConfig) string {
	status, err := json.Marshal(cfg.Status)
	if err != nil {
		return fmt.Sprintf("generation=%d status=<%v>", cfg.Generation, err)
	}
	return fmt.Sprintf("generation=%d status=%s", cfg.Generation, status)
}

// countBusyLogLines counts the controller log lines of busy dispatches of
// the config.
func countBusyLogLines(configName string) int {
	out, err := exec.Command("kubectl", "-n", utils.OperatorNamespace, "logs",
		"deployment/vrouter-operator-controller-manager", "-c", "manager").Output()
	Expect(err).NotTo(HaveOccurred(), "read the controller log")
	n := 0
	for line := range strings.SplitSeq(string(out), "\n") {
		if strings.Contains(line, busyLogMessage) && strings.Contains(line, configName) {
			n++
		}
	}
	return n
}

// guestHostname returns the live host name of the guest.
func guestHostname(g Gomega, guest busyRouterGuest) string {
	out, err := qgaGuestExec(guest.ns, guest.launcher, guest.domain, "/bin/hostname")
	g.Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

// guestLockHeld reports whether another process holds the apply lock: a
// non-blocking flock on the lock file fails then.
func guestLockHeld(g Gomega, guest busyRouterGuest) bool {
	out, err := qgaGuestExec(guest.ns, guest.launcher, guest.domain, "/bin/sh", "-c",
		"if flock -n "+guestApplyLockPath+" true; then echo free; else echo held; fi")
	g.Expect(err).NotTo(HaveOccurred())
	state := strings.TrimSpace(out)
	g.Expect(state).To(BeElementOf("free", "held"))
	return state == "held"
}

// guestLockHolder is a flock process in the guest that holds the apply lock
// for guestLockHold.
type guestLockHolder struct {
	guest busyRouterGuest
	pid   int64
	// ended is set once the guest agent reports that the holder exited. The
	// agent forgets a process after it reported its exit, so the result is
	// kept here.
	ended bool
}

// startGuestLockHolder starts the holder through the guest agent and waits
// until the holder runs and the lock is held. With -o flock keeps the lock
// descriptor from sleep, so the lock is free as soon as flock ends.
func startGuestLockHolder(guest busyRouterGuest) *guestLockHolder {
	By(fmt.Sprintf("holding the apply lock in the guest for %s", guestLockHold))
	holdSeconds := fmt.Sprintf("%d", int(guestLockHold.Seconds()))
	pid, err := qgaGuestSpawn(guest, "/usr/bin/flock", "-o", guestApplyLockPath, "/bin/sleep", holdSeconds)
	Expect(err).NotTo(HaveOccurred(), "start the lock holder")
	holder := &guestLockHolder{guest: guest, pid: pid}
	Eventually(func(g Gomega) {
		g.Expect(holder.exited(g)).To(BeFalse(), "the lock holder ended at once")
		g.Expect(guestLockHeld(g, guest)).To(BeTrue(), "the apply lock is not held yet")
	}, 30*time.Second, busyPoll).Should(Succeed())
	_, _ = fmt.Fprintf(GinkgoWriter, "lock holder runs as guest pid %d\n", pid)
	return holder
}

// exited reports whether the holder process has ended.
func (h *guestLockHolder) exited(g Gomega) bool {
	if h.ended {
		return true
	}
	ended, err := qgaGuestProcessExited(h.guest, h.pid)
	g.Expect(err).NotTo(HaveOccurred())
	h.ended = ended
	return ended
}

// release ends the holder and its sleep if they still run, and waits until
// the lock is free, so that a failed spec does not block the next apply.
func (h *guestLockHolder) release() {
	if !h.ended {
		By(fmt.Sprintf("ending the lock holder, guest pid %d", h.pid))
		_, err := qgaGuestExec(h.guest.ns, h.guest.launcher, h.guest.domain, "/bin/sh", "-c",
			fmt.Sprintf("pkill -P %d; kill %d; true", h.pid, h.pid))
		Expect(err).NotTo(HaveOccurred(), "end the lock holder")
	}
	Eventually(func(g Gomega) {
		g.Expect(guestLockHeld(g, h.guest)).To(BeFalse(), "the apply lock is still held")
	}, 30*time.Second, 2*time.Second).Should(Succeed())
}

// qgaGuestSpawn starts a command in the guest through the guest agent and
// returns its guest pid without waiting for it to exit.
func qgaGuestSpawn(guest busyRouterGuest, path string, args ...string) (int64, error) {
	payload, err := json.Marshal(utils.GuestExecCommand{
		Execute:   "guest-exec",
		Arguments: utils.GuestExecArguments{Path: path, Arg: args},
	})
	if err != nil {
		return 0, fmt.Errorf("marshal guest-exec command: %w", err)
	}
	resp, err := utils.VirshQGAOn("", guest.ns, guest.launcher, guest.domain, string(payload))
	if err != nil {
		return 0, fmt.Errorf("guest-exec dispatch: %w", err)
	}
	var pidResp struct {
		Return struct {
			Pid int64 `json:"pid"`
		} `json:"return"`
	}
	if err := json.Unmarshal([]byte(resp), &pidResp); err != nil {
		return 0, fmt.Errorf("parse guest-exec pid from %q: %w", resp, err)
	}
	if pidResp.Return.Pid == 0 {
		return 0, fmt.Errorf("no pid in guest-exec response: %s", resp)
	}
	return pidResp.Return.Pid, nil
}

// qgaGuestProcessExited asks the guest agent whether the process it started
// as pid has exited.
func qgaGuestProcessExited(guest busyRouterGuest, pid int64) (bool, error) {
	statusPayload := fmt.Sprintf(`{"execute":"guest-exec-status","arguments":{"pid":%d}}`, pid)
	resp, err := utils.VirshQGAOn("", guest.ns, guest.launcher, guest.domain, statusPayload)
	if err != nil {
		return false, fmt.Errorf("guest-exec-status: %w", err)
	}
	var status struct {
		Return struct {
			Exited bool `json:"exited"`
		} `json:"return"`
	}
	if err := json.Unmarshal([]byte(resp), &status); err != nil {
		return false, fmt.Errorf("parse guest-exec-status from %q: %w", resp, err)
	}
	return status.Return.Exited, nil
}

// phaseWatch polls the phase of a VRouterConfig in the background and keeps
// every phase change, so that a Failed phase between two assertions is seen.
type phaseWatch struct {
	mu      sync.Mutex
	changes []string
	last    string
	failed  bool
	done    chan struct{}
	stopped chan struct{}
	once    sync.Once
}

// startPhaseWatch starts polling the phase of the config every second.
func startPhaseWatch(ns, configName string) *phaseWatch {
	w := &phaseWatch{done: make(chan struct{}), stopped: make(chan struct{})}
	go func() {
		defer GinkgoRecover()
		defer close(w.stopped)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			out, err := exec.Command("kubectl", "-n", ns, "get", "vrouterconfig", configName,
				"-o", "jsonpath={.status.phase}").Output()
			if err == nil {
				w.record(strings.TrimSpace(string(out)))
			}
			select {
			case <-w.done:
				return
			case <-ticker.C:
			}
		}
	}()
	return w
}

func (w *phaseWatch) record(phase string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if phase == vrouterv1.PhaseFailed {
		w.failed = true
	}
	if phase != w.last {
		w.changes = append(w.changes, time.Now().UTC().Format("15:04:05")+" "+phase)
		w.last = phase
	}
}

// stop ends the polling and waits for it. It is safe to call twice.
func (w *phaseWatch) stop() {
	w.once.Do(func() { close(w.done) })
	<-w.stopped
}

func (w *phaseWatch) sawFailed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failed
}

func (w *phaseWatch) history() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Join(w.changes, ", ")
}

// dumpBusyRouterDiagnostics writes the config status, the phase history and
// the processes that hold locks in the guest to the GinkgoWriter.
func dumpBusyRouterDiagnostics(guest busyRouterGuest, configName string, watch *phaseWatch) {
	_, _ = fmt.Fprintf(GinkgoWriter, "===== busy-router diagnostics =====\n")
	_, _ = fmt.Fprintf(GinkgoWriter, "phase history: %s\n", watch.history())
	utils.DumpKubectl("-n", guest.ns, "get", "vrouterconfig", configName, "-o", "yaml")
	out, err := qgaGuestExec(guest.ns, guest.launcher, guest.domain, "/bin/sh", "-c",
		"ls -l "+guestApplyLockPath+" /root; echo '--- lslocks'; lslocks 2>&1; "+
			"echo '--- /proc/locks'; cat /proc/locks; "+
			"echo '--- processes'; ps -eo pid,ppid,etimes,args 2>&1 | grep -E '[f]lock|[s]leep|[v]router-apply|[v]bash'; true")
	if err != nil {
		_, _ = fmt.Fprintf(GinkgoWriter, "guest lock diagnostics failed: %v\n", err)
		return
	}
	_, _ = fmt.Fprintf(GinkgoWriter, "----- guest locks and processes -----\n%s\n", out)
}
