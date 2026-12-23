/*
Copyright 2026 The KubeVela Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

SPDX-License-Identifier: Apache-2.0
*/

package triggerservice

import (
	"context"
	"fmt"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	standardv1alpha1 "github.com/kubevela/kube-trigger/api/v1alpha1"
	"github.com/kubevela/kube-trigger/pkg/action"
	"github.com/kubevela/kube-trigger/pkg/engine"
)

const ownerKind = "TriggerService"

func ownerOf(key types.NamespacedName, uid types.UID) engine.Owner {
	return engine.Owner{Kind: ownerKind, Namespace: key.Namespace, Name: key.Name, UID: uid}
}

// notices are the owners whose status is to be written, one entry each.
type notices struct {
	mu      sync.Mutex
	pending map[types.NamespacedName]bool
	kick    chan struct{}
}

func newNotices() *notices {
	return &notices{pending: map[types.NamespacedName]bool{}, kick: make(chan struct{}, 1)}
}

// Notify asks for o's status to be written. It is the engine's OnChange, so
// it never blocks: the request waits in a set, one per owner, until
// forwardStatus hands it to the controller.
func (r *Reconciler) Notify(o engine.Owner) {
	n := r.notices
	if o.Kind != ownerKind || n == nil {
		return
	}
	n.mu.Lock()
	n.pending[types.NamespacedName{Namespace: o.Namespace, Name: o.Name}] = true
	n.mu.Unlock()
	select {
	case n.kick <- struct{}{}:
	default:
	}
}

// forwardStatus hands each owner Notify collected to the controller, until
// ctx ends.
func (r *Reconciler) forwardStatus(ctx context.Context) {
	n := r.notices
	for {
		select {
		case <-ctx.Done():
			return
		case <-n.kick:
		}
		n.mu.Lock()
		keys := n.pending
		n.pending = map[types.NamespacedName]bool{}
		n.mu.Unlock()
		for key := range keys {
			ts := &standardv1alpha1.TriggerService{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
			select {
			case r.statusEvents <- event.GenericEvent{Object: ts}:
			case <-ctx.Done():
				return
			}
		}
	}
}

// reconcileInEngine runs ts's triggers in the manager's engine. A trigger that
// cannot start is reported in the status, and the others run.
func (r *Reconciler) reconcileInEngine(ctx context.Context, ts *standardv1alpha1.TriggerService) (ctrl.Result, error) {
	owner := ownerOf(client.ObjectKeyFromObject(ts), ts.UID)
	cel := r.celExpressionsFor(ts)
	var triggers []engine.Trigger
	failed := map[int]string{}
	names := make([]string, 0, len(ts.Spec.Triggers))
	seen := map[string]bool{}
	for i, tm := range ts.Spec.Triggers {
		name := tm.Name
		if name == "" {
			name = fmt.Sprintf("trigger-%d", i)
		}
		names = append(names, name)
		if seen[name] {
			failed[i] = fmt.Sprintf("trigger %s is named twice: an unnamed trigger is named trigger-<index>", name)
			continue
		}
		seen[name] = true
		if tm.Suspend {
			continue
		}
		t, err := r.engineTrigger(ctx, ts, name, tm, cel)
		if err == nil {
			err = r.Engine.Validate(t)
		}
		if err != nil {
			failed[i] = err.Error()
			continue
		}
		triggers = append(triggers, t)
	}
	// A worker made before the engine is deleted first. Its pod may still run
	// for its termination grace period, so a firing in those seconds can run
	// in both.
	if err := r.deleteWorkers(ctx, ts); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Engine.Sync(owner, triggers); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, r.writeStatus(ctx, ts, names, failed)
}

func (r *Reconciler) engineTrigger(ctx context.Context, ts *standardv1alpha1.TriggerService, name string, tm standardv1alpha1.TriggerMeta, cel bool) (engine.Trigger, error) {
	a, err := action.NewCUEAction(ctx, r.Client, tm.Action, cel)
	if err != nil {
		return engine.Trigger{}, err
	}
	t, err := engine.FromMeta(name, tm, a)
	if err != nil {
		return engine.Trigger{}, err
	}
	t.Recorded = recorded(ts, name)
	return t, nil
}

// recorded is what ts's status last recorded of a trigger, for the engine to
// start from after the manager restarts.
func recorded(ts *standardv1alpha1.TriggerService, name string) *engine.TriggerStatus {
	for _, st := range ts.Status.Triggers {
		if st.Name != name {
			continue
		}
		r := &engine.TriggerStatus{Name: name, LastResult: engine.Result(st.LastResult), LastError: st.LastError}
		if st.LastFired != nil {
			t := st.LastFired.Time
			r.LastFired = &t
		}
		if len(st.Observed) > 0 {
			r.Observed = make(map[string]interface{}, len(st.Observed))
			for k, v := range st.Observed {
				r.Observed[k] = v
			}
		}
		for _, f := range st.History {
			r.History = append(r.History, engine.Firing{Time: f.Time.Time, Result: engine.Result(f.Result), Error: f.Error})
		}
		return r
	}
	return nil
}

// deleteWorkers removes a worker Deployment made for ts before it ran in the
// engine, so its triggers do not fire twice.
func (r *Reconciler) deleteWorkers(ctx context.Context, ts *standardv1alpha1.TriggerService) error {
	workers := &appsv1.DeploymentList{}
	if err := r.List(ctx, workers, client.InNamespace(ts.Namespace), client.MatchingLabels{triggerNameLabel: ts.Name}); err != nil {
		return err
	}
	for i := range workers.Items {
		w := &workers.Items[i]
		if !ownedBy(w, ts) {
			continue
		}
		if err := client.IgnoreNotFound(r.Delete(ctx, w)); err != nil {
			return err
		}
		logger.Infof("deleted worker %s/%s: TriggerService %s now runs in the manager", w.Namespace, w.Name, ts.Name)
	}
	return nil
}

// ownedBy matches the ownerReference createWorker writes, which marks no
// controller, by the TriggerService's UID.
func ownedBy(w metav1.Object, ts *standardv1alpha1.TriggerService) bool {
	for _, ref := range w.GetOwnerReferences() {
		if ref.UID == ts.UID && ref.Kind == standardv1alpha1.TriggerServiceKind {
			return true
		}
	}
	return false
}

func (r *Reconciler) writeStatus(ctx context.Context, ts *standardv1alpha1.TriggerService, names []string, failed map[int]string) error {
	byName := map[string]engine.TriggerStatus{}
	for _, st := range r.Engine.Status(ownerOf(client.ObjectKeyFromObject(ts), ts.UID)) {
		byName[st.Name] = st
	}
	status := standardv1alpha1.TriggerServiceStatus{}
	for i, name := range names {
		out := standardv1alpha1.TriggerStatus{Name: name, Error: failed[i], Suspended: ts.Spec.Triggers[i].Suspend}
		if st, ok := byName[name]; ok && out.Error == "" {
			out.LastFired = metaTime(st.LastFired)
			out.LastResult = string(st.LastResult)
			out.LastError = st.LastError
			out.NextFire = metaTime(st.NextFire)
			out.Waiting = st.Waiting
			out.Observed = observed(st.Observed)
			for _, f := range st.History {
				out.History = append(out.History, standardv1alpha1.TriggerFiring{Time: *metaTime(&f.Time), Result: string(f.Result), Error: f.Error})
			}
		} else {
			// A trigger suspended, or one that cannot start, is not in the
			// engine; it keeps what it recorded.
			out = priorStatus(ts, name, out)
		}
		if out.Error != "" || out.LastResult == string(engine.ResultFailed) {
			status.Failing++
		}
		if out.LastFired != nil && (status.LastFired == nil || status.LastFired.Before(out.LastFired)) {
			status.LastFired = out.LastFired
		}
		status.Triggers = append(status.Triggers, out)
	}
	status.Summary = summary(ts.Spec.Triggers)
	if equality.Semantic.DeepEqual(ts.Status, status) {
		return nil
	}
	ts.Status = status
	return r.Status().Update(ctx, ts)
}

// summary counts triggers, and those suspended.
func summary(triggers []standardv1alpha1.TriggerMeta) string {
	suspended := 0
	for _, t := range triggers {
		if t.Suspend {
			suspended++
		}
	}
	if suspended == 0 {
		return fmt.Sprint(len(triggers))
	}
	return fmt.Sprintf("%d (%d suspended)", len(triggers), suspended)
}

// priorStatus is out with the firings ts's status recorded for name.
func priorStatus(ts *standardv1alpha1.TriggerService, name string, out standardv1alpha1.TriggerStatus) standardv1alpha1.TriggerStatus {
	for _, st := range ts.Status.Triggers {
		if st.Name == name {
			out.LastFired, out.LastResult, out.LastError = st.LastFired, st.LastResult, st.LastError
			out.Observed, out.History = st.Observed, st.History
		}
	}
	return out
}

// observed is what a poll source last found, as status shows it.
func observed(data map[string]interface{}) map[string]string {
	if len(data) == 0 {
		return nil
	}
	out := make(map[string]string, len(data))
	for k, v := range data {
		out[k] = fmt.Sprint(v)
	}
	return out
}

func metaTime(t *time.Time) *metav1.Time {
	if t == nil {
		return nil
	}
	m := metav1.NewTime(t.Truncate(time.Second))
	return &m
}
