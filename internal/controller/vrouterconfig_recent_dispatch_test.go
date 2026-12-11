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
	"errors"
	"fmt"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	providertypes "github.com/tjjh89017/vrouter-operator/internal/provider/types"
)

// recentSetup dispatches a Pending config c1 once through applyConfig and
// returns the reconciler, the API, the target, the clock, and the copy that
// the dispatch was decided on, which is the copy a lagging cache serves.
func recentSetup(t *testing.T) (*VRouterConfigReconciler, client.Client, *vrouterv1.VRouterTarget, *time.Time,
	*vrouterv1.VRouterConfig) {
	t.Helper()
	r, cl, target, clock := lostResultSetup(t)
	withFinalizer := fetchConfig(t, cl, "c1")
	withFinalizer.Finalizers = []string{vrouterv1.FinalizerName}
	if err := cl.Update(t.Context(), withFinalizer); err != nil {
		t.Fatal(err)
	}
	stale := fetchConfig(t, cl, "c1")
	if _, err := r.applyConfig(t.Context(), stale.DeepCopy(), staticPidProvider{pid: 42}, nil); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if r.recent.holdsBack(stale, target, *clock) != 42 {
		t.Fatal("the copy from before the recorded dispatch is not held back")
	}
	return r, cl, target, clock, stale
}

// Every path that dispatches the same generation again on purpose is not
// held back by the remembered dispatch: a later status write gives the cache
// a new copy, and a reboot or a reapply request ends the memory itself. Only
// the copy from before the dispatch is held back, and only for a bounded
// time.
func TestRecentDispatch_PurposefulRedispatchIsNotHeldBack(t *testing.T) {
	lost := fmt.Errorf("guest agent: %w", providertypes.ErrExecResultLost)
	cases := map[string]func(t *testing.T, r *VRouterConfigReconciler, cl client.Client,
		target *vrouterv1.VRouterTarget, clock *time.Time, stale *vrouterv1.VRouterConfig) *vrouterv1.VRouterConfig{
		"lost result": func(t *testing.T, r *VRouterConfigReconciler, cl client.Client, _ *vrouterv1.VRouterTarget,
			_ *time.Time, _ *vrouterv1.VRouterConfig) *vrouterv1.VRouterConfig {
			if _, err := r.handleLostResult(t.Context(), fetchConfig(t, cl, "c1"), lost); err != nil {
				t.Fatal(err)
			}
			return fetchConfig(t, cl, "c1")
		},
		"apply busy": func(t *testing.T, r *VRouterConfigReconciler, cl client.Client, _ *vrouterv1.VRouterTarget,
			_ *time.Time, _ *vrouterv1.VRouterConfig) *vrouterv1.VRouterConfig {
			if _, err := r.resetApplyBusy(t.Context(), fetchConfig(t, cl, "c1")); err != nil {
				t.Fatal(err)
			}
			return fetchConfig(t, cl, "c1")
		},
		"unconfirmed": func(t *testing.T, r *VRouterConfigReconciler, cl client.Client, _ *vrouterv1.VRouterTarget,
			_ *time.Time, _ *vrouterv1.VRouterConfig) *vrouterv1.VRouterConfig {
			if _, err := r.retryUnconfirmed(t.Context(), fetchConfig(t, cl, "c1"), errors.New("no answer")); err != nil {
				t.Fatal(err)
			}
			return fetchConfig(t, cl, "c1")
		},
		// Another config asks for the reapply from its own cached copy; the
		// cache of c1 can still be the stale copy.
		"reapply request": func(t *testing.T, r *VRouterConfigReconciler, cl client.Client, _ *vrouterv1.VRouterTarget,
			_ *time.Time, stale *vrouterv1.VRouterConfig) *vrouterv1.VRouterConfig {
			if err := r.requestReapply(t.Context(), fetchConfig(t, cl, "c1")); err != nil {
				t.Fatal(err)
			}
			return stale
		},
		"reboot after the dispatch": func(_ *testing.T, _ *VRouterConfigReconciler, _ client.Client,
			target *vrouterv1.VRouterTarget, clock *time.Time, stale *vrouterv1.VRouterConfig) *vrouterv1.VRouterConfig {
			reboot := metav1.NewTime(clock.Add(time.Second))
			target.Status.LastRebootTime = &reboot
			return stale
		},
		"new generation": func(_ *testing.T, _ *VRouterConfigReconciler, _ client.Client, _ *vrouterv1.VRouterTarget,
			_ *time.Time, stale *vrouterv1.VRouterConfig) *vrouterv1.VRouterConfig {
			next := stale.DeepCopy()
			next.Generation++
			return next
		},
		"memory older than the bound": func(_ *testing.T, _ *VRouterConfigReconciler, _ client.Client,
			_ *vrouterv1.VRouterTarget, clock *time.Time, stale *vrouterv1.VRouterConfig) *vrouterv1.VRouterConfig {
			*clock = clock.Add(recentDispatchMaxAge)
			return stale
		},
		"config deleted": func(t *testing.T, r *VRouterConfigReconciler, cl client.Client, _ *vrouterv1.VRouterTarget,
			_ *time.Time, stale *vrouterv1.VRouterConfig) *vrouterv1.VRouterConfig {
			if err := cl.Delete(t.Context(), fetchConfig(t, cl, "c1")); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(stale)}); err != nil {
				t.Fatal(err)
			}
			return stale
		},
	}
	for name, after := range cases {
		t.Run(name, func(t *testing.T) {
			r, cl, target, clock, stale := recentSetup(t)
			next := after(t, r, cl, target, clock, stale)
			if r.recent.holdsBack(next, target, *clock) != 0 {
				t.Fatalf("copy %s (status %+v) is held back, want a dispatch", next.ResourceVersion, next.Status)
			}
		})
	}
}

// A dispatch whose record could not be written leaves no memory: the next
// reconcile must be free to dispatch again.
func TestRecentDispatch_FailedRecordIsNotRemembered(t *testing.T) {
	r, cl, target, clock := lostResultSetup(t)
	stale := fetchConfig(t, cl, "c1")
	r.Client = interceptor.NewClient(cl.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return apierrors.NewServiceUnavailable("etcd down")
		},
	})
	if _, err := r.applyConfig(t.Context(), stale.DeepCopy(), staticPidProvider{pid: 42}, nil); err == nil {
		t.Fatal("dispatch with a failing record write returned no error")
	}
	if r.recent.holdsBack(stale, target, *clock) != 0 {
		t.Fatal("a dispatch without a record holds back the next dispatch")
	}
}

// The reconcile of the stale copy makes no provider call and no write, and
// polls after the exec poll interval.
func TestRecentDispatch_StaleCopyMakesNoCallAndNoWrite(t *testing.T) {
	r, cl, _, _, stale := recentSetup(t)
	writes := 0
	r.Client = interceptor.NewClient(cl.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption) error {
			if out, ok := obj.(*vrouterv1.VRouterConfig); ok {
				stale.DeepCopyInto(out)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			writes++
			return apierrors.NewConflict(schema.GroupResource{Resource: "vrouterconfigs"}, "c1", errors.New("stale"))
		},
	})
	res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(stale)})
	if err != nil || res.RequeueAfter != execPollInterval || writes != 0 {
		t.Fatalf("reconcile of the stale copy = %+v, %v with %d writes; want a poll after %s and no write",
			res, err, writes, execPollInterval)
	}
}

// changingProvider changes the config while its script starts, as another
// writer can, so the record of the dispatch is written on a newer copy.
type changingProvider struct {
	staticPidProvider
	t      *testing.T
	cl     client.Client
	change func(*vrouterv1.VRouterConfig)
}

func (p *changingProvider) ExecScript(ctx context.Context, config, commands string, save bool) (int64, error) {
	cur := fetchConfig(p.t, p.cl, "c1")
	p.change(cur)
	if err := p.cl.Update(ctx, cur); err != nil {
		p.t.Fatalf("update: %v", err)
	}
	return p.staticPidProvider.ExecScript(ctx, config, commands, save)
}

// A spec change while the script starts: the record is written on the copy
// of the new generation, and the memory still holds back the copy of the
// generation that was dispatched.
func TestRecentDispatch_SpecChangeDuringDispatchStillHolds(t *testing.T) {
	r, cl, target, clock := lostResultSetup(t)
	withFinalizer := fetchConfig(t, cl, "c1")
	withFinalizer.Finalizers = []string{vrouterv1.FinalizerName}
	if err := cl.Update(t.Context(), withFinalizer); err != nil {
		t.Fatal(err)
	}
	stale := fetchConfig(t, cl, "c1")
	prov := &changingProvider{staticPidProvider: staticPidProvider{pid: 42}, t: t, cl: cl,
		change: func(c *vrouterv1.VRouterConfig) { c.Spec.Config = "set system host-name z"; c.Generation = 2 }}
	if _, err := r.applyConfig(t.Context(), stale.DeepCopy(), prov, nil); err != nil {
		t.Fatal(err)
	}
	if pid := r.recent.holdsBack(stale, target, *clock); pid != 42 {
		t.Fatalf("the copy the dispatch was decided on is not held back (pid %d), want 42", pid)
	}
}
