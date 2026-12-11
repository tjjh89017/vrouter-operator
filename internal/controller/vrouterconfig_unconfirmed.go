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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// maxUnconfirmedDispatches bounds the dispatches of one generation whose
// outcome stays unconfirmed. Each retry can run the apply on the router
// again: a configuration that cuts the agent's management path, with the
// agent's rollback on disconnect, is applied and rolled back on every
// dispatch. Three dispatches cover a lost acknowledgement and then leave the
// decision to a person.
const maxUnconfirmedDispatches = 3

// maxLostResults bounds the dispatches of one generation whose result was
// lost: the guest agent no longer knew the pid when the controller asked for
// it. Each such dispatch ran the apply on the router. A guest reboot during
// an apply loses one result, and a reboot that the target records starts the
// count again; a result that is lost on every dispatch has a cause that a
// new dispatch does not change, for example an apply output above the exec
// output cap of a remote KubeVirt API server, or an apply that restarts the
// guest agent. Three dispatches, as for unconfirmed applies, then leave the
// decision to a person.
const maxLostResults = 3

// dispatchCounts counts, per VRouterConfig, the dispatches of one generation
// that ended in one kind of unknown outcome (unconfirmed, or result lost).
// The count lives in memory, so the status schema stays as it is; an
// operator restart starts it again. The zero value is ready to use.
type dispatchCounts struct {
	mu      sync.Mutex
	records map[k8stypes.NamespacedName]unconfirmedRecord
}

// unconfirmedRecord counts the dispatches of one generation. A dispatch of
// another generation starts the count again.
//
// The key is the generation alone, not the reboot stamp of the dispatch: for
// a remote KubeVirt target, every dispatch stamps its own dispatch time as
// the handled reboot, so a key with that stamp would change on each retry and
// the bound would never be reached. A target reboot needs no key of its own:
// the count is removed when the config reaches Applied or Failed, so a
// reboot that dispatches such a config again starts at zero.
type unconfirmedRecord struct {
	generation int64
	count      int
	// lastStart is the start time of the exec of the last counted dispatch,
	// when known.
	lastStart *metav1.Time
}

// add counts one unconfirmed dispatch of the generation recorded in the
// status of cfg, and returns the count for it.
func (u *dispatchCounts) add(cfg *vrouterv1.VRouterConfig) int {
	return u.addStarted(cfg, nil)
}

// addStarted is add for a dispatch whose exec started at started.
func (u *dispatchCounts) addStarted(cfg *vrouterv1.VRouterConfig, started *metav1.Time) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.records == nil {
		u.records = make(map[k8stypes.NamespacedName]unconfirmedRecord)
	}
	key := k8stypes.NamespacedName{Namespace: cfg.Namespace, Name: cfg.Name}
	generation := dispatchedGeneration(cfg)
	rec := u.records[key]
	if rec.generation != generation {
		rec = unconfirmedRecord{generation: generation}
	}
	rec.count++
	rec.lastStart = started
	u.records[key] = rec
	return rec.count
}

// rebootSinceLast reports whether reboot is later than the start of the exec
// of the last counted dispatch of cfg. The generation is not compared: a
// count of another generation is not used, so forgetting it changes nothing.
func (u *dispatchCounts) rebootSinceLast(cfg *vrouterv1.VRouterConfig, reboot *metav1.Time) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	rec, ok := u.records[k8stypes.NamespacedName{Namespace: cfg.Namespace, Name: cfg.Name}]
	return ok && rec.lastStart != nil && reboot != nil && reboot.After(rec.lastStart.Time)
}

// count returns the count of the generation recorded in the status of cfg,
// without a change.
func (u *dispatchCounts) count(cfg *vrouterv1.VRouterConfig) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	rec, ok := u.records[k8stypes.NamespacedName{Namespace: cfg.Namespace, Name: cfg.Name}]
	if !ok || rec.generation != dispatchedGeneration(cfg) {
		return 0
	}
	return rec.count
}

// forget removes the count of the config key, once the config is Applied,
// Failed or gone.
func (u *dispatchCounts) forget(key k8stypes.NamespacedName) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.records, key)
}

func (u *dispatchCounts) len() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.records)
}
