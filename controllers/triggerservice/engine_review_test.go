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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	standardv1alpha1 "github.com/kubevela/kube-trigger/api/v1alpha1"
	"github.com/kubevela/kube-trigger/pkg/engine"
)

func TestADuplicateNameIsReportedAndTheOthersRun(t *testing.T) {
	ts := triggerService(nil, onSecret("", "record"), onSecret("trigger-0", "record"), onSecret("other", "record"))
	r := newEngineReconciler(t, ts)
	require.NoError(t, reconcile(t, r, ts))

	got := &standardv1alpha1.TriggerService{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(ts), got))
	require.Len(t, got.Status.Triggers, 3)
	require.Empty(t, got.Status.Triggers[0].Error)
	require.Contains(t, got.Status.Triggers[1].Error, "named twice")
	require.Empty(t, got.Status.Triggers[2].Error)
	require.Len(t, r.Engine.Status(ownerOf(client.ObjectKeyFromObject(ts), ts.UID)), 2)
}

func TestAFailedTriggerKeepsWhatStatusRecorded(t *testing.T) {
	ts := triggerService(nil, onSecret("bad", "no-such-action"))
	fired := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	ts.Status.Triggers = []standardv1alpha1.TriggerStatus{{Name: "bad", LastFired: &fired, LastResult: "Succeeded",
		History: []standardv1alpha1.TriggerFiring{{Time: fired, Result: "Succeeded"}}}}
	r := newEngineReconciler(t, ts)
	require.NoError(t, reconcile(t, r, ts))

	got := &standardv1alpha1.TriggerService{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(ts), got))
	st := got.Status.Triggers[0]
	require.Contains(t, st.Error, "no-such-action")
	require.Len(t, st.History, 1)
	require.Equal(t, "Succeeded", st.LastResult)
}

func TestTheOldWorkerGoesBeforeTheEngineRuns(t *testing.T) {
	ts := triggerService(nil, onSecret("", "record"))
	isController := true
	worker := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Namespace: "team-a", Name: "redeploy", Labels: map[string]string{triggerNameLabel: "redeploy"},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: standardv1alpha1.GroupVersion.String(), Kind: ownerKind,
			Name: "redeploy", UID: "uid-1", Controller: &isController}},
	}}
	r := newEngineReconciler(t, ts, worker)
	// A worker that cannot be deleted keeps the triggers out of the engine.
	r.Client = deleteRefused{r.Client}
	require.Error(t, reconcile(t, r, ts))
	require.Empty(t, r.Engine.Watches())
}

type deleteRefused struct{ client.Client }

func (deleteRefused) Delete(context.Context, client.Object, ...client.DeleteOption) error {
	return context.DeadlineExceeded
}

func TestLeavingTheEngineClearsItsStatus(t *testing.T) {
	ts := triggerService(nil, onSecret("", "record"))
	r := newEngineReconciler(t, ts)
	require.NoError(t, reconcile(t, r, ts))

	got := &standardv1alpha1.TriggerService{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(ts), got))
	require.NotEmpty(t, got.Status.Triggers)
	got.Spec.Worker = &standardv1alpha1.Worker{}
	require.NoError(t, r.Update(context.Background(), got))
	_ = reconcile(t, r, ts)

	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(ts), got))
	require.Empty(t, got.Status.Triggers)
}

func TestNotifyCoalescesAndKeepsEveryOwner(t *testing.T) {
	r := &Reconciler{statusEvents: make(chan event.GenericEvent, 1), notices: newNotices()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.forwardStatus(ctx)
	for i := 0; i < 3; i++ {
		for _, n := range []string{"a", "b", "c"} {
			r.Notify(ownerOf(types.NamespacedName{Namespace: "team-a", Name: n}, ""))
		}
	}
	seen := map[string]bool{}
	deadline := time.After(2 * time.Second)
	for len(seen) < 3 {
		select {
		case ev := <-r.statusEvents:
			seen[ev.Object.GetName()] = true
		case <-deadline:
			t.Fatalf("got %v, want a, b and c", seen)
		}
	}
}

func TestNotifyIgnoresOtherOwnersAndAnIdleController(t *testing.T) {
	idle := &Reconciler{}
	idle.Notify(ownerOf(types.NamespacedName{Namespace: "team-a", Name: "x"}, ""))

	r := &Reconciler{statusEvents: make(chan event.GenericEvent, 1), notices: newNotices()}
	r.Notify(engine.Owner{Kind: "Application", Namespace: "team-a", Name: "x"})
	require.Empty(t, r.notices.pending)
}

func TestForwardStatusStopsWithItsContext(t *testing.T) {
	r := &Reconciler{statusEvents: make(chan event.GenericEvent), notices: newNotices()}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.forwardStatus(ctx); close(done) }()
	// Nothing reads statusEvents, so the forward blocks until ctx ends.
	r.Notify(ownerOf(types.NamespacedName{Namespace: "team-a", Name: "x"}, ""))
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("forwardStatus did not stop")
	}
}

func TestAnUnchangedStatusIsNotWritten(t *testing.T) {
	ts := triggerService(nil, onSecret("", "record"))
	r := newEngineReconciler(t, ts)
	require.NoError(t, reconcile(t, r, ts))
	got := &standardv1alpha1.TriggerService{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(ts), got))
	rv := got.ResourceVersion

	require.NoError(t, reconcile(t, r, ts))
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(ts), got))
	require.Equal(t, rv, got.ResourceVersion)
}

func TestASourceThatCannotBeReadIsReported(t *testing.T) {
	bad := onSecret("bad", "record")
	bad.Source.Type = "webhook"
	ts := triggerService(nil, bad, onSecret("good", "record"))
	r := newEngineReconciler(t, ts)
	require.NoError(t, reconcile(t, r, ts))
	got := &standardv1alpha1.TriggerService{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(ts), got))
	require.Contains(t, got.Status.Triggers[0].Error, "webhook")
	require.Empty(t, got.Status.Triggers[1].Error)
	require.Equal(t, 1, got.Status.Failing)
}
