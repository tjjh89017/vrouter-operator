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

// unconfirmedDispatches counts, per VRouterConfig, the dispatches of one
// generation whose outcome stayed unconfirmed. The count lives in memory, so
// the status schema stays as it is; an operator restart starts it again.
// The zero value is ready to use.
type unconfirmedDispatches struct {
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
}

// add counts one unconfirmed dispatch of the generation recorded in the
// status of cfg, and returns the count for it.
func (u *unconfirmedDispatches) add(cfg *vrouterv1.VRouterConfig) int {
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
	u.records[key] = rec
	return rec.count
}

// forget removes the count of the config key, once the config is Applied,
// Failed or gone.
func (u *unconfirmedDispatches) forget(key k8stypes.NamespacedName) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.records, key)
}

func (u *unconfirmedDispatches) len() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.records)
}
