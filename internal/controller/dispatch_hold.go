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
	"sync"
	"time"

	k8stypes "k8s.io/apimachinery/pkg/types"
)

// dispatchHolds keeps, per VRouterConfig, the earliest time of its next
// apply dispatch, after an apply run that must be retried later.
//
// A RequeueAfter alone does not make a reconcile wait: every write to the
// config, and every event of a watched object, queues the config again at
// once. The dispatch decision therefore asks dispatchHolds first.
//
// The holds live in memory, not in the status: a reconcile that starts right
// after the write that set a hold sees it even when the cache does not show
// that write yet, and no CRD field is needed. An operator restart loses
// them, which costs at most one early dispatch per config.
type dispatchHolds struct {
	mu    sync.Mutex
	holds map[k8stypes.NamespacedName]dispatchHold
}

type dispatchHold struct {
	notBefore time.Time
	// generation is the generation that waits. A newer generation is not
	// held: its spec may no longer meet the cause of the wait.
	generation int64
}

// hold makes the next dispatch of generation of key wait until notBefore. A
// hold of the same generation that ends later stays: a short wait, such as
// the one after a lost result, must not cut a longer one short.
func (h *dispatchHolds) hold(key k8stypes.NamespacedName, generation int64, notBefore time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.holds == nil {
		h.holds = map[k8stypes.NamespacedName]dispatchHold{}
	}
	if held, ok := h.holds[key]; ok && held.generation == generation && held.notBefore.After(notBefore) {
		return
	}
	h.holds[key] = dispatchHold{notBefore: notBefore, generation: generation}
}

// remaining returns how long a dispatch of generation of key must still
// wait at now. It is zero when key has no hold, when the hold has passed,
// and when the hold is for another generation. A hold that no longer holds
// is removed, so a hold lives only while its config waits: the requeue at
// the end of the wait removes it, also when the config then leaves the
// retry in a way that writes no Applied or Failed.
func (h *dispatchHolds) remaining(key k8stypes.NamespacedName, generation int64, now time.Time) time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	held, ok := h.holds[key]
	if !ok {
		return 0
	}
	if held.generation != generation || !now.Before(held.notBefore) {
		delete(h.holds, key)
		return 0
	}
	return held.notBefore.Sub(now)
}

// release removes the hold of key.
func (h *dispatchHolds) release(key k8stypes.NamespacedName) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.holds, key)
}
