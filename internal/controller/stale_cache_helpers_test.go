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
	"context"
	"reflect"
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
)

// staleCache stands in for an informer cache that has not received the
// watch events of the latest writes yet. Get of a frozen object returns the
// frozen copy; when lists are frozen, List of VRouterTargets returns the
// frozen copies in place of the current ones. Writes and all other reads go
// to the API.
type staleCache struct {
	mu          sync.Mutex
	frozen      map[staleKey]client.Object
	listsFrozen bool
}

type staleKey struct {
	kind string
	key  client.ObjectKey
}

func keyOf(obj client.Object, key client.ObjectKey) staleKey {
	return staleKey{kind: reflect.Indirect(reflect.ValueOf(obj)).Type().Name(), key: key}
}

// freeze takes the current copy of obj from the API. Get serves that copy
// from now on; List serves it too after freezeLists.
func (s *staleCache) freeze(t *testing.T, api client.Client, obj client.Object) {
	t.Helper()
	cp, ok := obj.DeepCopyObject().(client.Object)
	if !ok {
		t.Fatalf("%T is not a client.Object", obj)
	}
	if err := api.Get(t.Context(), client.ObjectKeyFromObject(obj), cp); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frozen == nil {
		s.frozen = map[staleKey]client.Object{}
	}
	s.frozen[keyOf(cp, client.ObjectKeyFromObject(cp))] = cp
}

// freezeListsOnly makes the frozen copies visible to List but not to Get:
// the reconcile lists stale copies, and a read for a retry sees the API.
func (s *staleCache) freezeListsOnly() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listsFrozen = true
}

// catchUp delivers the pending watch events: every read goes to the API.
func (s *staleCache) catchUp() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.frozen = nil
	s.listsFrozen = false
}

func (s *staleCache) client(api client.WithWatch) client.Client {
	return interceptor.NewClient(api, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			s.mu.Lock()
			f := s.frozen[keyOf(obj, key)]
			lists := s.listsFrozen
			s.mu.Unlock()
			if f == nil || lists {
				return c.Get(ctx, key, obj, opts...)
			}
			reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(f.DeepCopyObject()).Elem())
			return nil
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			targets, ok := list.(*vrouterv1.VRouterTargetList)
			if !ok {
				return nil
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if !s.listsFrozen {
				return nil
			}
			for i := range targets.Items {
				item := &targets.Items[i]
				if f, ok := s.frozen[keyOf(item, client.ObjectKeyFromObject(item))].(*vrouterv1.VRouterTarget); ok {
					f.DeepCopyInto(item)
				}
			}
			return nil
		},
	})
}

// ownWriteQueue drives a ProxmoxCluster reconciler the way the manager does
// when every own write starts a reconcile: each write that changes an
// object queues one more reconcile, and that reconcile reads the
// ProxmoxCluster as it was right after that write. The informer cache has
// the event that queued the reconcile, and maybe no later one. A reconcile
// that returns an error queues one more reconcile that reads the API.
type ownWriteQueue struct {
	api     client.WithWatch
	cluster client.ObjectKey

	mu sync.Mutex
	// events holds, per write that changed an object, the ProxmoxCluster
	// as it was right after that write.
	events []*vrouterv1.ProxmoxCluster
	// view is the ProxmoxCluster copy served by Get in the reconcile that
	// runs now; nil reads the API.
	view *vrouterv1.ProxmoxCluster
}

func (q *ownWriteQueue) client() client.Client {
	return interceptor.NewClient(q.api, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			q.mu.Lock()
			view := q.view
			q.mu.Unlock()
			if pc, ok := obj.(*vrouterv1.ProxmoxCluster); ok && view != nil && key == q.cluster {
				view.DeepCopyInto(pc)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			return q.record(ctx, c, obj, func() error { return c.Update(ctx, obj, opts...) })
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			return q.record(ctx, c, obj, func() error { return c.Patch(ctx, obj, patch, opts...) })
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			return q.record(ctx, c, obj, func() error { return c.SubResource(sub).Update(ctx, obj, opts...) })
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			return q.record(ctx, c, obj, func() error { return c.SubResource(sub).Patch(ctx, obj, patch, opts...) })
		},
	})
}

// record runs write and queues an event when the write changed the object.
// The API server stores no new version, and sends no event, for a write
// that changes nothing; the fake client would still raise the
// resourceVersion, so the versions are compared without it.
func (q *ownWriteQueue) record(ctx context.Context, c client.Reader, obj client.Object, write func() error) error {
	before := q.read(ctx, c, obj)
	if err := write(); err != nil {
		return err
	}
	after := q.read(ctx, c, obj)
	if before != nil && after != nil {
		before.SetResourceVersion("")
		after.SetResourceVersion("")
		if equality.Semantic.DeepEqual(before, after) {
			return nil
		}
	}
	var cluster vrouterv1.ProxmoxCluster
	if err := c.Get(ctx, q.cluster, &cluster); err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.events = append(q.events, &cluster)
	return nil
}

func (q *ownWriteQueue) read(ctx context.Context, c client.Reader, obj client.Object) client.Object {
	cp, ok := obj.DeepCopyObject().(client.Object)
	if !ok {
		return nil
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(obj), cp); err != nil {
		return nil
	}
	return cp
}

// drainLimit bounds a drain: a controller whose own writes keep queueing
// reconciles stops here.
const drainLimit = 30

// drain runs reconcile for the queued reconciles, first one that reads the
// API, until the queue is empty or drainLimit reconciles ran. It returns the
// number of reconciles that ran.
func (q *ownWriteQueue) drain(t *testing.T, reconcile func() error) int {
	t.Helper()
	queue := []*vrouterv1.ProxmoxCluster{nil}
	runs := 0
	for len(queue) > 0 && runs < drainLimit {
		q.mu.Lock()
		q.view = queue[0]
		seen := len(q.events)
		q.mu.Unlock()
		queue = queue[1:]
		err := reconcile()
		runs++
		q.mu.Lock()
		queue = append(queue, q.events[seen:]...)
		q.view = nil
		q.mu.Unlock()
		if err != nil {
			queue = append(queue, nil)
		}
	}
	return runs
}
