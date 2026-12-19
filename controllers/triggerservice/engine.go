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

// Notify asks for o's status to be written. It is the engine's OnChange, so
// it never blocks: a full channel drops the request, and the next reconcile
// writes the status anyway.
func (r *Reconciler) Notify(o engine.Owner) {
	if o.Kind != ownerKind || r.statusEvents == nil {
		return
	}
	ts := &standardv1alpha1.TriggerService{ObjectMeta: metav1.ObjectMeta{Namespace: o.Namespace, Name: o.Name}}
	select {
	case r.statusEvents <- event.GenericEvent{Object: ts}:
	default:
	}
}

// reconcileInEngine runs ts's triggers in the manager's engine. A trigger that
// cannot start is reported in the status, and the others run.
func (r *Reconciler) reconcileInEngine(ctx context.Context, ts *standardv1alpha1.TriggerService) (ctrl.Result, error) {
	owner := ownerOf(client.ObjectKeyFromObject(ts), ts.UID)
	cel := r.celExpressionsFor(ts)
	var triggers []engine.Trigger
	failed := map[string]string{}
	names := make([]string, 0, len(ts.Spec.Triggers))
	for i, tm := range ts.Spec.Triggers {
		name := tm.Name
		if name == "" {
			name = fmt.Sprintf("trigger-%d", i)
		}
		names = append(names, name)
		t, err := r.engineTrigger(ctx, name, tm, cel)
		if err == nil {
			err = r.Engine.Validate(t)
		}
		if err != nil {
			failed[name] = err.Error()
			continue
		}
		triggers = append(triggers, t)
	}
	if err := r.Engine.Sync(owner, triggers); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.deleteWorkers(ctx, ts); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, r.writeStatus(ctx, ts, names, failed)
}

func (r *Reconciler) engineTrigger(ctx context.Context, name string, tm standardv1alpha1.TriggerMeta, cel bool) (engine.Trigger, error) {
	src, err := engine.ParseSource(tm.Source.Type, tm.Source.Properties)
	if err != nil {
		return engine.Trigger{}, err
	}
	a, err := action.NewCUEAction(ctx, r.Client, tm.Action, cel)
	if err != nil {
		return engine.Trigger{}, err
	}
	return engine.Trigger{Name: name, Source: src, Filter: tm.Filter, Action: a}, nil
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
		if !metav1.IsControlledBy(w, ts) {
			continue
		}
		if err := client.IgnoreNotFound(r.Delete(ctx, w)); err != nil {
			return err
		}
		logger.Infof("deleted worker %s/%s: TriggerService %s now runs in the manager", w.Namespace, w.Name, ts.Name)
	}
	return nil
}

func (r *Reconciler) writeStatus(ctx context.Context, ts *standardv1alpha1.TriggerService, names []string, failed map[string]string) error {
	byName := map[string]engine.TriggerStatus{}
	for _, st := range r.Engine.Status(ownerOf(client.ObjectKeyFromObject(ts), ts.UID)) {
		byName[st.Name] = st
	}
	status := standardv1alpha1.TriggerServiceStatus{}
	for _, name := range names {
		out := standardv1alpha1.TriggerStatus{Name: name, Error: failed[name]}
		if st, ok := byName[name]; ok {
			out.LastFired = metaTime(st.LastFired)
			out.LastResult = string(st.LastResult)
			out.LastError = st.LastError
			out.NextFire = metaTime(st.NextFire)
			out.Waiting = st.Waiting
		}
		status.Triggers = append(status.Triggers, out)
	}
	if equality.Semantic.DeepEqual(ts.Status, status) {
		return nil
	}
	ts.Status = status
	return r.Status().Update(ctx, ts)
}

func metaTime(t *time.Time) *metav1.Time {
	if t == nil {
		return nil
	}
	m := metav1.NewTime(t.Truncate(time.Second))
	return &m
}
