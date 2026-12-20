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

package engine

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"

	rwtypes "github.com/kubevela/kube-trigger/pkg/source/builtin/k8sresourcewatcher/types"
)

// installable is a REST mapper a kind can be added to while the engine reads it.
type installable struct {
	meta.RESTMapper
	mu sync.RWMutex
	m  *meta.DefaultRESTMapper
}

func (i *installable) RESTMapping(gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.m.RESTMapping(gk, versions...)
}

func (i *installable) install(gvk schema.GroupVersionKind) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.m.Add(gvk, meta.RESTScopeNamespace)
}

func TestAKindInstalledLaterIsWatched(t *testing.T) {
	cli := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		configMapGVR: "ConfigMapList",
	})
	m := meta.NewDefaultRESTMapper(nil)
	mapper := &installable{RESTMapper: m, m: m}
	e, err := New(Options{RetryInterval: 20 * time.Millisecond,
		Clients: func(context.Context, string) (dynamic.Interface, meta.RESTMapper, error) { return cli, mapper, nil }})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = e.Start(ctx) }()

	o := Owner{Kind: "Application", Namespace: "shop", Name: "shop"}
	r := &recorder{}
	require.NoError(t, e.Sync(o, []Trigger{{Name: "on-cm", Action: r,
		Source: Source{Resource: &ResourceSource{APIVersion: "v1", Kind: "ConfigMap", Namespace: "shop"}}}}))
	require.NotEmpty(t, e.Status(o)[0].Waiting)

	mapper.install(configMapGVK)
	require.Eventually(t, func() bool { return e.Status(o)[0].Waiting == "" }, 2*time.Second, 10*time.Millisecond)
	require.Len(t, e.Watches(), 1)
	_, err = cli.Resource(configMapGVR).Namespace("shop").Create(ctx,
		object(configMapGVK, "shop", "cfg", time.Now().Add(time.Second), nil), metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return r.count() == 1 }, 2*time.Second, 10*time.Millisecond)
}

func TestADeleteFires(t *testing.T) {
	f := newFixture(t, Options{})
	o := Owner{Kind: "Application", Namespace: "shop", Name: "shop"}
	r := &recorder{}
	tr := secretTrigger("on-delete", "shop", r)
	tr.Source.Resource.Events = []rwtypes.EventType{rwtypes.EventTypeDelete}
	require.NoError(t, f.engine.Sync(o, []Trigger{tr}))
	waitWatching(t, f, o)

	s := object(secretGVK, "shop", "creds", time.Now().Add(time.Second), nil)
	f.create(s)
	f.delete(s)
	require.Eventually(t, func() bool { return r.count() == 1 }, 2*time.Second, 10*time.Millisecond)
	ev := r.last().Context["event"].(rwtypes.Event)
	require.Equal(t, rwtypes.EventTypeDelete, ev.Type)
}

func TestAClusterScopedKindFires(t *testing.T) {
	f := newFixture(t, Options{})
	o := Owner{Kind: "Application", Namespace: "shop", Name: "shop"}
	r := &recorder{}
	require.NoError(t, f.engine.Sync(o, []Trigger{{Name: "on-ns", Action: r,
		Source: Source{Resource: &ResourceSource{APIVersion: "v1", Kind: "Namespace"}}}}))
	waitWatching(t, f, o)

	f.create(object(namespaceGVK, "", "team-b", time.Now().Add(time.Second), nil))
	require.Eventually(t, func() bool { return r.count() == 1 }, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, "team-b", r.last().Context["data"].(metav1.Object).GetName())
}

func TestACELFilterRunsInTheEngine(t *testing.T) {
	f := newFixture(t, Options{})
	o := Owner{Kind: "Application", Namespace: "shop", Name: "shop"}
	r := &recorder{}
	tr := secretTrigger("on-db", "shop", r)
	tr.Filter = `$(context.data.metadata.name == "db")`
	require.NoError(t, f.engine.Sync(o, []Trigger{tr}))
	waitWatching(t, f, o)

	f.create(object(secretGVK, "shop", "other", time.Now().Add(time.Second), nil))
	f.create(object(secretGVK, "shop", "db", time.Now().Add(time.Second), nil))
	require.Eventually(t, func() bool { return r.count() == 1 }, 2*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 1, r.count())
	require.Equal(t, "db", r.last().Context["data"].(metav1.Object).GetName())
}

func TestAFilterThatFailsKeepsNothing(t *testing.T) {
	f := newFixture(t, Options{})
	o := Owner{Kind: "Application", Namespace: "shop", Name: "shop"}
	r := &recorder{}
	tr := secretTrigger("on-missing", "shop", r)
	tr.Filter = `$(context.data.spec.replicas > 1)`
	require.NoError(t, f.engine.Sync(o, []Trigger{tr}))
	waitWatching(t, f, o)

	f.create(object(secretGVK, "shop", "db", time.Now().Add(time.Second), nil))
	time.Sleep(200 * time.Millisecond)
	require.Zero(t, r.count())
}

func TestTheCacheDropsWhatNoTriggerReads(t *testing.T) {
	f := newFixture(t, Options{})
	o := Owner{Kind: "Application", Namespace: "shop", Name: "shop"}
	r := &recorder{}
	require.NoError(t, f.engine.Sync(o, []Trigger{{Name: "on-cm", Action: r,
		Source: Source{Resource: &ResourceSource{APIVersion: "v1", Kind: "ConfigMap", Namespace: "shop"}}}}))
	waitWatching(t, f, o)

	cm := object(configMapGVK, "shop", "cfg", time.Now().Add(time.Second), nil)
	cm.SetAnnotations(map[string]string{lastAppliedAnnotation: "{}", "team": "shop"})
	cm.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "kubectl"}})
	f.create(cm)
	require.Eventually(t, func() bool { return r.count() == 1 }, 2*time.Second, 10*time.Millisecond)
	got := r.last().Context["data"].(metav1.Object)
	require.Equal(t, map[string]string{"team": "shop"}, got.GetAnnotations())
	require.Empty(t, got.GetManagedFields())
}

func TestCacheTransformPassesOtherObjectsThrough(t *testing.T) {
	in := &metav1.Status{Message: "not unstructured"}
	out, err := cacheTransform(secretResource, false)(in)
	require.NoError(t, err)
	require.Same(t, in, out)
}

func TestAFullQueueDropsTheFiring(t *testing.T) {
	f := newFixture(t, Options{Workers: 1, QueueSize: 1})
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	tr := ownerTrigger("on-phase", nil, ActionFunc(func(context.Context, Event) error { <-release; return nil }))
	tr.Concurrency = ConcurrencyAllow
	require.NoError(t, f.engine.Sync(o, []Trigger{tr}))
	for i := 0; i < 3; i++ {
		f.engine.Emit(o, "application", "running", nil)
	}
	require.Eventually(t, func() bool {
		for _, h := range f.engine.Status(o)[0].History {
			if h.Result == ResultDropped {
				return true
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond)
}

func TestRemovingATriggerCancelsItsDebounce(t *testing.T) {
	f := newFixture(t, Options{})
	o := Owner{Kind: "Application", Namespace: "shop", Name: "shop"}
	r := &recorder{}
	tr := secretTrigger("on-secret", "shop", r)
	tr.Debounce = 200 * time.Millisecond
	require.NoError(t, f.engine.Sync(o, []Trigger{tr}))
	waitWatching(t, f, o)

	f.create(object(secretGVK, "shop", "creds", time.Now().Add(time.Second), nil))
	require.Eventually(t, func() bool {
		tr := f.engine.triggerOf(o, "on-secret")
		tr.mu.Lock()
		defer tr.mu.Unlock()
		return len(tr.debounce) == 1
	}, 2*time.Second, 5*time.Millisecond)
	f.engine.Remove(o)
	time.Sleep(400 * time.Millisecond)
	require.Zero(t, r.count())
}

func TestSyncDropsTriggersNoLongerGiven(t *testing.T) {
	f := newFixture(t, Options{})
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	a, b := &recorder{}, &recorder{}
	require.NoError(t, f.engine.Sync(o, []Trigger{ownerTrigger("a", nil, a), ownerTrigger("b", nil, b)}))
	require.NoError(t, f.engine.Sync(o, []Trigger{ownerTrigger("a", nil, a)}))
	require.Len(t, f.engine.Status(o), 1)
	f.engine.Emit(o, "application", "running", nil)
	require.Eventually(t, func() bool { return a.count() == 1 }, 2*time.Second, 10*time.Millisecond)
	require.Zero(t, b.count())

	require.NoError(t, f.engine.Sync(o, nil))
	require.Empty(t, f.engine.Status(o))
	f.engine.mu.Lock()
	defer f.engine.mu.Unlock()
	require.NotContains(t, f.engine.owners, o.String(), "an owner with no triggers is forgotten")
}

func TestARecordedHistoryIsCappedOnStart(t *testing.T) {
	rec := &TriggerStatus{}
	for i := 0; i < HistoryLength+2; i++ {
		rec.History = append(rec.History, Firing{Time: time.Now(), Result: ResultSucceeded})
	}
	tr := ownerTrigger("on-phase", nil, &recorder{})
	tr.Recorded = rec
	require.Len(t, recorded(tr).History, HistoryLength)
}

func TestAScheduleTakesItsTimeZone(t *testing.T) {
	s := ScheduleSource{Schedule: "0 2 * * *", TimeZone: "Europe/Dublin"}
	require.Equal(t, "TZ=Europe/Dublin 0 2 * * *", scheduleSpec(s))
	require.Error(t, Check(Trigger{Name: "x", Action: &recorder{},
		Source: Source{Schedule: &ScheduleSource{Schedule: "0 2 * * *", TimeZone: "Nowhere/Atlantis"}}}))
}

func TestValidateKeepsToTheEnginesNamespace(t *testing.T) {
	f := newFixture(t, Options{Namespace: "shop"})
	require.NoError(t, f.engine.Validate(secretTrigger("x", "shop", &recorder{})))
	require.Error(t, f.engine.Validate(secretTrigger("x", "elsewhere", &recorder{})))
	require.True(t, f.engine.NeedLeaderElection())
}

func TestNewNeedsClients(t *testing.T) {
	_, err := New(Options{})
	require.Error(t, err)
}

func TestOptionsDefaults(t *testing.T) {
	o := Options{MaxRetries: -1, Workers: -1, Timeout: -time.Second}
	o.defaults()
	require.Zero(t, o.MaxRetries)
	require.Equal(t, 4, o.Workers)
	require.Equal(t, time.Minute, o.Timeout)
}

func TestCheckRefusesAnIncompleteSource(t *testing.T) {
	for name, src := range map[string]Source{
		"a resource with no kind":   {Resource: &ResourceSource{APIVersion: "v1"}},
		"a schedule with no spec":   {Schedule: &ScheduleSource{}},
		"two sources":               {Schedule: &ScheduleSource{Schedule: "@hourly"}, Owner: &OwnerSource{Kind: "application"}},
		"a poll with no target":     {Poll: &PollSource{Kind: "helm-repository"}},
		"owner events with no kind": {Owner: &OwnerSource{}},
	} {
		require.Error(t, Check(Trigger{Name: "x", Action: &recorder{}, Source: src}), name)
	}
}

func TestAPollWithNoIntervalTakesTheDefault(t *testing.T) {
	s := newPollSub(&trigger{}, PollSource{Kind: "helm-repository", Target: newFakeTarget("repo", "1")}, nil)
	require.Equal(t, DefaultPollInterval, s.interval)
	require.False(t, sameFound(map[string]interface{}{"a": 1}, map[string]interface{}{"a": 1, "b": 2}))
	require.True(t, sameFound(map[string]interface{}{"a": 1}, map[string]interface{}{"a": "1"}), "status records values as strings")
}

// waitWatching waits until o's triggers are attached to their watches and
// each watch's informer has finished its first list.
func waitWatching(t *testing.T, f *fixture, o Owner) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, st := range f.engine.Status(o) {
			if st.Waiting != "" {
				return false
			}
		}
		return f.engine.pool.synced()
	}, 2*time.Second, 10*time.Millisecond)
}

// synced reports whether the pool runs a watch and every watch has synced.
func (p *watchPool) synced() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.watches) == 0 {
		return false
	}
	for _, w := range p.watches {
		if !w.informer.HasSynced() {
			return false
		}
	}
	return true
}
