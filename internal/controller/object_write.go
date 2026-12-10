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
	"fmt"
	"reflect"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// writeStatus writes the status of obj, the copy read in this reconcile,
// with Update. The resourceVersion of obj makes the API server reject the
// write when obj was a stale copy or the object changed since it was read,
// so a value decided from an old copy never replaces a newer one. write
// names the write for the log.
func writeStatus(ctx context.Context, c client.Client, obj client.Object, write string) error {
	return checkWrite(ctx, c.Status().Update(ctx, obj), obj, write)
}

// writeObject writes the metadata and spec of obj with Update, under the
// same resourceVersion check as writeStatus.
func writeObject(ctx context.Context, c client.Client, obj client.Object, write string) error {
	return checkWrite(ctx, c.Update(ctx, obj), obj, write)
}

// checkWrite logs a write conflict at info level, with the object and the
// write, and returns every error with the write and the object named. The
// reconcile returns the error, so the manager queues the object again with
// its rate limiter, and the next reconcile decides again from a newer copy.
func checkWrite(ctx context.Context, err error, obj client.Object, write string) error {
	if err == nil {
		return nil
	}
	kind := kindOf(obj)
	key := client.ObjectKeyFromObject(obj)
	if apierrors.IsConflict(err) {
		logf.FromContext(ctx).Info("write rejected because the "+kind+" changed since it was read; reconcile queued again",
			"kind", kind, "object", key.String(), "write", write)
	}
	return fmt.Errorf("%s on %s %s: %w", write, kind, key, err)
}

func kindOf(obj client.Object) string {
	return reflect.Indirect(reflect.ValueOf(obj)).Type().Name()
}

// writeStatusFact writes a fact into the status of obj: an observation that
// cannot be made again before the next reconcile could write it, so a
// dropped write loses it. set writes the fact into a copy and reports
// whether the fact still belongs on it; on obj itself, the copy read in this
// reconcile, it is called with retry false and its answer is not used. On a
// conflict, writeStatusFact reads newer copies through c and writes the fact
// again with set(newer, true). A copy with the resourceVersion that was just
// rejected comes from a cache that has not caught up yet and is skipped.
// When set refuses a newer copy, or the retries run out, the conflict is
// returned as from writeStatus.
func writeStatusFact[T client.Object](ctx context.Context, c client.Client, obj T, write string,
	set func(obj T, retry bool) bool) error {
	set(obj, false)
	err := c.Status().Update(ctx, obj)
	if !apierrors.IsConflict(err) {
		return checkWrite(ctx, err, obj, write)
	}
	rejected := obj.GetResourceVersion()
	// The same budget as the fact records of the VRouterConfig controller:
	// about one second in total.
	backoff := factRetry
	for attempt := 1; backoff.Steps > 0; attempt++ {
		timer := time.NewTimer(backoff.Step())
		select {
		case <-ctx.Done():
			timer.Stop()
			return checkWrite(ctx, err, obj, write)
		case <-timer.C:
		}
		newer, ok := obj.DeepCopyObject().(T)
		if !ok {
			return checkWrite(ctx, err, obj, write)
		}
		if getErr := c.Get(ctx, client.ObjectKeyFromObject(obj), newer); getErr != nil {
			return checkWrite(ctx, getErr, obj, write)
		}
		if newer.GetResourceVersion() == rejected {
			continue
		}
		if !set(newer, true) {
			break
		}
		err = c.Status().Update(ctx, newer)
		if err == nil {
			reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(newer).Elem())
			logf.FromContext(ctx).Info("fact recorded on a newer copy after a write conflict",
				"kind", kindOf(obj), "object", client.ObjectKeyFromObject(obj).String(),
				"write", write, "attempts", attempt)
			return nil
		}
		if !apierrors.IsConflict(err) {
			return checkWrite(ctx, err, obj, write)
		}
		rejected = newer.GetResourceVersion()
	}
	return checkWrite(ctx, err, obj, write)
}
