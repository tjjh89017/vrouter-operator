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
	"sigs.k8s.io/controller-runtime/pkg/client"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// recentDispatchMaxAge bounds how long a recorded dispatch holds back a
// dispatch from a cached copy that does not show it yet. The informer
// normally delivers the record within milliseconds; a cache that is behind
// for longer has a broken watch, and then the resourceVersion check of the
// dispatch record is the only guard, as before.
const recentDispatchMaxAge = 30 * time.Second

// recentDispatch is the last dispatch of one config whose record this process
// wrote.
type recentDispatch struct {
	generation int64
	pid        int64
	at         time.Time
	// readVersion is the resourceVersion of the copy that the dispatch was
	// decided on. A cached copy with that version is the stale copy.
	readVersion string
}

// recentDispatches remembers, per config, the last dispatch whose record this
// process wrote. Any status write of the config queues a reconcile, and so
// does a write of its target or a kubeconfig recheck; such a reconcile can
// read the copy from before the dispatch while the cache has not caught up,
// and would dispatch the same generation again. The zero value is ready to
// use.
type recentDispatches struct {
	mu sync.Mutex
	m  map[k8stypes.NamespacedName]recentDispatch
}

// remember stores the dispatch of cfg whose record has just been written.
// generation and readVersion are those of the copy the dispatch was decided
// on: when the record was written on a newer copy, cfg holds that copy,
// whose generation can be newer.
func (d *recentDispatches) remember(cfg *vrouterv1.VRouterConfig, generation int64, readVersion string, pid int64,
	now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.m == nil {
		d.m = make(map[k8stypes.NamespacedName]recentDispatch)
	}
	d.m[client.ObjectKeyFromObject(cfg)] = recentDispatch{
		generation: generation, pid: pid, at: now, readVersion: readVersion,
	}
}

// forget removes the entry of the config with this key.
func (d *recentDispatches) forget(key k8stypes.NamespacedName) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.m, key)
}

// holdsBack returns the handle of the remembered dispatch when cfg is the
// stale copy of a dispatch that this process recorded, and 0 otherwise. The
// stale copy has the same generation, the same resourceVersion as the copy
// the dispatch was decided on, no reboot recorded on the target since, and
// not older than recentDispatchMaxAge. Every other copy ends the entry: the
// cache has caught up with the record or a later write, the generation has
// changed, or the target asks for a re-apply after a reboot. A dispatch that
// a later write asks for on purpose (a lost or busy result, a reapply
// request, a conflict release) changes the resourceVersion, so it is never
// held back.
func (d *recentDispatches) holdsBack(cfg *vrouterv1.VRouterConfig, target *vrouterv1.VRouterTarget, now time.Time) int64 {
	key := client.ObjectKeyFromObject(cfg)
	d.mu.Lock()
	defer d.mu.Unlock()
	e, ok := d.m[key]
	if !ok {
		return 0
	}
	reboot := target.Status.LastRebootTime
	if cfg.Generation == e.generation && cfg.ResourceVersion == e.readVersion &&
		now.Sub(e.at) < recentDispatchMaxAge && (reboot == nil || !reboot.After(e.at)) {
		return e.pid
	}
	delete(d.m, key)
	return 0
}
