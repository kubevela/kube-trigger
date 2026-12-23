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
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/kubevela/kube-trigger/api/core/v1alpha1"
	standardv1alpha1 "github.com/kubevela/kube-trigger/api/v1alpha1"
	"github.com/kubevela/kube-trigger/controllers/utils"
	"github.com/kubevela/kube-trigger/pkg/engine"
)

func newEngineReconciler(t *testing.T, objs ...client.Object) *Reconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, standardv1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	action := &corev1alpha1.ActionDefinition{
		ObjectMeta: metav1.ObjectMeta{Namespace: "vela-system", Name: "record"},
		Spec: corev1alpha1.ActionDefinitionSpec{Templates: map[string]string{
			"main.cue": "parameter: {message: *\"\" | string}",
		}},
	}
	cli := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&standardv1alpha1.TriggerService{}).
		WithObjects(append(objs, action)...).Build()

	dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, meta.RESTScopeNamespace)
	e, err := engine.New(engine.Options{Clients: func(context.Context, string) (dynamic.Interface, meta.RESTMapper, error) {
		return dyn, mapper, nil
	}})
	require.NoError(t, err)
	return &Reconciler{Client: cli, Scheme: scheme, Engine: e}
}

func triggerService(worker *standardv1alpha1.Worker, triggers ...standardv1alpha1.TriggerMeta) *standardv1alpha1.TriggerService {
	return &standardv1alpha1.TriggerService{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "redeploy", UID: "uid-1"},
		Spec:       standardv1alpha1.TriggerServiceSpec{Worker: worker, Triggers: triggers},
	}
}

func onSecret(name, actionType string) standardv1alpha1.TriggerMeta {
	return standardv1alpha1.TriggerMeta{
		Name: name,
		Source: standardv1alpha1.Source{Type: engine.SourceTypeResourceWatcher, Properties: &runtime.RawExtension{
			Raw: []byte(`{"apiVersion":"v1","kind":"Secret","namespace":"team-a"}`)}},
		Action: standardv1alpha1.ActionMeta{Type: actionType},
	}
}

func reconcile(t *testing.T, r *Reconciler, ts *standardv1alpha1.TriggerService) error {
	t.Helper()
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ts.Namespace, Name: ts.Name}})
	return err
}

func TestTriggerServiceRunsInTheEngine(t *testing.T) {
	ts := triggerService(nil, onSecret("", "record"))
	r := newEngineReconciler(t, ts)
	require.NoError(t, reconcile(t, r, ts))

	require.Equal(t, map[string]int{"local//v1, Resource=secrets": 1}, r.Engine.Watches())
	workers := &appsv1.DeploymentList{}
	require.NoError(t, r.List(context.Background(), workers))
	require.Empty(t, workers.Items, "no worker Deployment")

	got := &standardv1alpha1.TriggerService{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(ts), got))
	require.Equal(t, []standardv1alpha1.TriggerStatus{{Name: "trigger-0"}}, got.Status.Triggers)
}

func TestABadTriggerIsReportedAndTheOthersRun(t *testing.T) {
	ts := triggerService(nil, onSecret("good", "record"), onSecret("bad", "no-such-action"))
	r := newEngineReconciler(t, ts)
	require.NoError(t, reconcile(t, r, ts))

	got := &standardv1alpha1.TriggerService{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(ts), got))
	require.Len(t, got.Status.Triggers, 2)
	require.Equal(t, "good", got.Status.Triggers[0].Name)
	require.Empty(t, got.Status.Triggers[0].Error)
	require.Contains(t, got.Status.Triggers[1].Error, "no-such-action")
	require.Equal(t, map[string]int{"local//v1, Resource=secrets": 1}, r.Engine.Watches())
}

func TestAWorkerFromBeforeTheEngineIsDeleted(t *testing.T) {
	ts := triggerService(nil, onSecret("", "record"))
	worker := oldWorker(ts)
	someoneElses := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Namespace: "team-a", Name: "lookalike", Labels: map[string]string{triggerNameLabel: "redeploy"},
	}}
	earlier := triggerService(nil, onSecret("", "record"))
	earlier.UID = "uid-0"
	anEarlierOnes := oldWorker(earlier)
	anEarlierOnes.Name = "from-a-deleted-trigger-service"
	r := newEngineReconciler(t, ts, worker, someoneElses, anEarlierOnes)
	require.NoError(t, reconcile(t, r, ts))

	workers := &appsv1.DeploymentList{}
	require.NoError(t, r.List(context.Background(), workers))
	var left []string
	for _, w := range workers.Items {
		left = append(left, w.Name)
	}
	require.ElementsMatch(t, []string{"lookalike", "from-a-deleted-trigger-service"}, left,
		"only the TriggerService's own worker goes")
}

// oldWorker is a worker Deployment marked as createWorker marks it.
func oldWorker(ts *standardv1alpha1.TriggerService) *appsv1.Deployment {
	w := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Namespace: ts.Namespace, Name: ts.Name, Labels: map[string]string{triggerNameLabel: ts.Name},
	}}
	utils.SetOwnerReference(w, ts)
	return w
}

func TestAWorkerTakesTheTriggersOutOfTheEngine(t *testing.T) {
	ts := triggerService(nil, onSecret("", "record"))
	r := newEngineReconciler(t, ts)
	require.NoError(t, reconcile(t, r, ts))
	require.NotEmpty(t, r.Engine.Watches())

	got := &standardv1alpha1.TriggerService{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(ts), got))
	got.Spec.Worker = &standardv1alpha1.Worker{}
	require.NoError(t, r.Update(context.Background(), got))
	_ = reconcile(t, r, ts) // the worker path needs a worker Definition this test does not install
	require.Empty(t, r.Engine.Watches())
}

func TestADeletedTriggerServiceLeavesTheEngine(t *testing.T) {
	ts := triggerService(nil, onSecret("", "record"))
	r := newEngineReconciler(t, ts)
	require.NoError(t, reconcile(t, r, ts))
	require.NoError(t, r.Delete(context.Background(), ts))
	require.NoError(t, reconcile(t, r, ts))
	require.Empty(t, r.Engine.Watches())
}

func TestASuspendedTriggerDoesNotRun(t *testing.T) {
	paused := onSecret("paused", "record")
	paused.Suspend = true
	ts := triggerService(nil, onSecret("running", "record"), paused)
	ts.Spec.Triggers[0].Source.Properties = &runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Secret","namespace":"team-b"}`)}
	r := newEngineReconciler(t, ts)
	require.NoError(t, reconcile(t, r, ts))

	require.Equal(t, map[string]int{"local//v1, Resource=secrets": 1}, r.Engine.Watches(), "only the running trigger watches")
	require.Len(t, r.Engine.Status(ownerOf(client.ObjectKeyFromObject(ts), ts.UID)), 1)
	got := &standardv1alpha1.TriggerService{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(ts), got))
	require.False(t, got.Status.Triggers[0].Suspended)
	require.True(t, got.Status.Triggers[1].Suspended)
	require.Equal(t, "2 (1 suspended)", got.Status.Summary)
}

func TestStatusCountsWhatIsFailing(t *testing.T) {
	ts := triggerService(nil, onSecret("good", "record"), onSecret("bad", "no-such-action"))
	r := newEngineReconciler(t, ts)
	require.NoError(t, reconcile(t, r, ts))
	got := &standardv1alpha1.TriggerService{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(ts), got))
	require.Equal(t, 1, got.Status.Failing)
	require.Nil(t, got.Status.LastFired)
}

func TestARestartKeepsWhatStatusRecorded(t *testing.T) {
	fired := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
	earlier := metav1.NewTime(fired.Add(-time.Hour))
	ts := triggerService(nil, onSecret("rotate", "record"))
	ts.Status = standardv1alpha1.TriggerServiceStatus{Triggers: []standardv1alpha1.TriggerStatus{{
		Name: "rotate", LastFired: &fired, LastResult: "Failed", LastError: "no luck",
		Observed: map[string]string{"version": "1.2.0"},
		History: []standardv1alpha1.TriggerFiring{
			{Time: fired, Result: "Failed", Error: "no luck"},
			{Time: earlier, Result: "Succeeded"},
		},
	}}}
	// A new reconciler is a new engine, as after the manager restarts.
	r := newEngineReconciler(t, ts)
	require.NoError(t, reconcile(t, r, ts))

	got := &standardv1alpha1.TriggerService{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(ts), got))
	st := got.Status.Triggers[0]
	require.Equal(t, fired.Time, st.LastFired.Time)
	require.Equal(t, "Failed", st.LastResult)
	require.Equal(t, "no luck", st.LastError)
	require.Equal(t, map[string]string{"version": "1.2.0"}, st.Observed)
	require.Len(t, st.History, 2)
	require.Equal(t, fired.Time, got.Status.LastFired.Time)
	require.Equal(t, 1, got.Status.Failing, "its last action failed")
}
