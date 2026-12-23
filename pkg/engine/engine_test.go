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
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"

	rwtypes "github.com/kubevela/kube-trigger/pkg/source/builtin/k8sresourcewatcher/types"
)

var (
	secretGVK    = schema.GroupVersionKind{Version: "v1", Kind: "Secret"}
	configMapGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	configMapGVK = schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
	namespaceGVR = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	namespaceGVK = schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}
)

type fixture struct {
	t      *testing.T
	ctx    context.Context
	cli    *fake.FakeDynamicClient
	engine *Engine
}

func newFixture(t *testing.T, opts Options, objs ...runtime.Object) *fixture {
	t.Helper()
	cli := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		secretResource: "SecretList",
		configMapGVR:   "ConfigMapList",
		namespaceGVR:   "NamespaceList",
	}, objs...)
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(secretGVK, meta.RESTScopeNamespace)
	mapper.Add(configMapGVK, meta.RESTScopeNamespace)
	mapper.Add(namespaceGVK, meta.RESTScopeRoot)
	opts.Clients = func(context.Context, string) (dynamic.Interface, meta.RESTMapper, error) { return cli, mapper, nil }
	if opts.RetryInterval == 0 {
		opts.RetryInterval = 50 * time.Millisecond
	}
	e, err := New(opts)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = e.Start(ctx) }()
	return &fixture{t: t, ctx: ctx, cli: cli, engine: e}
}

func object(gvk schema.GroupVersionKind, ns, name string, created time.Time, fields map[string]interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{}}
	for k, v := range fields {
		u.Object[k] = v
	}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace(ns)
	u.SetName(name)
	u.SetCreationTimestamp(metav1.NewTime(created))
	return u
}

func (f *fixture) create(u *unstructured.Unstructured) {
	f.t.Helper()
	_, err := f.cli.Resource(gvrOf(u)).Namespace(u.GetNamespace()).Create(f.ctx, u, metav1.CreateOptions{})
	require.NoError(f.t, err)
}

func (f *fixture) update(u *unstructured.Unstructured) {
	f.t.Helper()
	_, err := f.cli.Resource(gvrOf(u)).Namespace(u.GetNamespace()).Update(f.ctx, u, metav1.UpdateOptions{})
	require.NoError(f.t, err)
}

func (f *fixture) delete(u *unstructured.Unstructured) {
	f.t.Helper()
	require.NoError(f.t, f.cli.Resource(gvrOf(u)).Namespace(u.GetNamespace()).Delete(f.ctx, u.GetName(), metav1.DeleteOptions{}))
}

func gvrOf(u *unstructured.Unstructured) schema.GroupVersionResource {
	switch u.GetKind() {
	case "ConfigMap":
		return configMapGVR
	case "Namespace":
		return namespaceGVR
	}
	return secretResource
}

// recorder is an action that keeps what it was given.
type recorder struct {
	mu     sync.Mutex
	events []Event
}

func (r *recorder) Run(_ context.Context, ev Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
	return nil
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events)
}

func (r *recorder) last() Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.events[len(r.events)-1]
}

func secretTrigger(name, ns string, a Action) Trigger {
	return Trigger{
		Name:   name,
		Source: Source{Resource: &ResourceSource{APIVersion: "v1", Kind: "Secret", Namespace: ns}},
		Action: a,
	}
}

const wait, tick = 3 * time.Second, 10 * time.Millisecond

func TestOwnersShareOneWatch(t *testing.T) {
	f := newFixture(t, Options{})
	a, b := &recorder{}, &recorder{}
	ownerA := Owner{Kind: "TriggerService", Namespace: "team-a", Name: "a"}
	ownerB := Owner{Kind: "TriggerService", Namespace: "team-b", Name: "b"}
	require.NoError(t, f.engine.Sync(ownerA, []Trigger{secretTrigger("on-secret", "team-a", a)}))
	require.NoError(t, f.engine.Sync(ownerB, []Trigger{secretTrigger("on-secret", "team-b", b)}))

	require.Equal(t, map[string]int{"local//v1, Resource=secrets": 2}, f.engine.Watches())

	f.create(object(secretGVK, "team-a", "creds", time.Now().Add(time.Second), nil))
	require.Eventually(t, func() bool { return a.count() == 1 }, wait, tick)
	require.Equal(t, 0, b.count(), "an event in team-a reaches team-a's trigger only")

	f.engine.Remove(ownerA)
	require.Equal(t, map[string]int{"local//v1, Resource=secrets": 1}, f.engine.Watches())
	f.engine.Remove(ownerB)
	require.Empty(t, f.engine.Watches(), "the watch stops once no trigger wants it")
}

func TestSyncKeepsTheWatchWhenOnlyTheActionChanges(t *testing.T) {
	f := newFixture(t, Options{})
	first, second := &recorder{}, &recorder{}
	o := Owner{Kind: "Application", Namespace: "shop", Name: "shop"}
	require.NoError(t, f.engine.Sync(o, []Trigger{secretTrigger("on-secret", "shop", first)}))
	before := f.engine.pool.watches[watchKey{cluster: localCluster, gvr: secretResource}]

	changed := secretTrigger("on-secret", "shop", second)
	changed.Filter = `context.event.type == "create"`
	require.NoError(t, f.engine.Sync(o, []Trigger{changed}))
	after := f.engine.pool.watches[watchKey{cluster: localCluster, gvr: secretResource}]
	require.Same(t, before, after, "a changed filter or action keeps the informer")

	f.create(object(secretGVK, "shop", "creds", time.Now().Add(time.Second), nil))
	require.Eventually(t, func() bool { return second.count() == 1 }, wait, tick)
	require.Equal(t, 0, first.count())
}

func TestSyncMovesTheWatchWhenTheSourceChanges(t *testing.T) {
	f := newFixture(t, Options{})
	r := &recorder{}
	o := Owner{Kind: "Application", Namespace: "shop", Name: "shop"}
	require.NoError(t, f.engine.Sync(o, []Trigger{secretTrigger("on-change", "shop", r)}))
	moved := Trigger{Name: "on-change", Action: r,
		Source: Source{Resource: &ResourceSource{APIVersion: "v1", Kind: "ConfigMap", Namespace: "shop"}}}
	require.NoError(t, f.engine.Sync(o, []Trigger{moved}))
	require.Equal(t, map[string]int{"local//v1, Resource=configmaps": 1}, f.engine.Watches())
}

func TestCreateFiresOnlyForObjectsMadeAfterTheTrigger(t *testing.T) {
	old := object(secretGVK, "shop", "old", time.Now().Add(-time.Hour), nil)
	f := newFixture(t, Options{}, old)
	r := &recorder{}
	o := Owner{Kind: "Application", Namespace: "shop", Name: "shop"}
	require.NoError(t, f.engine.Sync(o, []Trigger{secretTrigger("on-secret", "shop", r)}))

	f.create(object(secretGVK, "shop", "new", time.Now().Add(time.Second), nil))
	require.Eventually(t, func() bool { return r.count() == 1 }, wait, tick)
	require.Equal(t, "new", r.last().Context["data"].(metav1.Object).GetName())
}

func TestMatchByNameAndLabels(t *testing.T) {
	f := newFixture(t, Options{})
	byName, byLabel := &recorder{}, &recorder{}
	o := Owner{Kind: "Application", Namespace: "shop", Name: "shop"}
	require.NoError(t, f.engine.Sync(o, []Trigger{
		{Name: "by-name", Action: byName,
			Source: Source{Resource: &ResourceSource{APIVersion: "v1", Kind: "Secret", Namespace: "shop", Name: "db"}}},
		{Name: "by-label", Action: byLabel,
			Source: Source{Resource: &ResourceSource{APIVersion: "v1", Kind: "Secret", Namespace: "shop",
				MatchingLabels: map[string]string{"tier": "web"}}}},
	}))
	other := object(secretGVK, "shop", "other", time.Now().Add(time.Second), nil)
	f.create(other)
	db := object(secretGVK, "shop", "db", time.Now().Add(time.Second), nil)
	f.create(db)
	web := object(secretGVK, "shop", "web", time.Now().Add(time.Second), nil)
	web.SetLabels(map[string]string{"tier": "web"})
	f.create(web)

	require.Eventually(t, func() bool { return byName.count() == 1 && byLabel.count() == 1 }, wait, tick)
	require.Equal(t, "db", byName.last().Context["data"].(metav1.Object).GetName())
	require.Equal(t, "web", byLabel.last().Context["data"].(metav1.Object).GetName())
}

func TestSecretValuesAreHashedButChangesShow(t *testing.T) {
	creds := object(secretGVK, "shop", "creds", time.Now().Add(-time.Hour),
		map[string]interface{}{"data": map[string]interface{}{"password": "aHVudGVyMg=="}})
	f := newFixture(t, Options{}, creds)
	r := &recorder{}
	o := Owner{Kind: "Application", Namespace: "shop", Name: "shop"}
	tr := secretTrigger("on-secret", "shop", r)
	tr.Filter = `context.changed.data != _|_`
	require.NoError(t, f.engine.Sync(o, []Trigger{tr}))
	require.Eventually(t, func() bool {
		w := f.engine.pool.watches[watchKey{cluster: localCluster, gvr: secretResource}]
		return w != nil && w.informer.HasSynced()
	}, wait, tick)

	relabelled := creds.DeepCopy()
	relabelled.SetLabels(map[string]string{"touched": "yes"})
	f.update(relabelled)
	rotated := relabelled.DeepCopy()
	rotated.Object["data"] = map[string]interface{}{"password": "bmV3"}
	f.update(rotated)

	require.Eventually(t, func() bool { return r.count() == 1 }, wait, tick)
	data := r.last().Context["data"].(*unstructured.Unstructured).Object["data"].(map[string]interface{})
	require.True(t, strings.HasPrefix(data["password"].(string), hashedPrefix), "the value is not held")
	require.NotContains(t, data["password"], "bmV3")
}

func TestDebounceFiresOnceForABurst(t *testing.T) {
	cm := object(configMapGVK, "shop", "settings", time.Now().Add(-time.Hour), nil)
	f := newFixture(t, Options{}, cm)
	r := &recorder{}
	o := Owner{Kind: "Application", Namespace: "shop", Name: "shop"}
	require.NoError(t, f.engine.Sync(o, []Trigger{{
		Name: "on-settings", Action: r, Debounce: 200 * time.Millisecond,
		Source: Source{Resource: &ResourceSource{APIVersion: "v1", Kind: "ConfigMap", Namespace: "shop",
			Events: []rwtypes.EventType{rwtypes.EventTypeUpdate}}},
	}}))
	require.Eventually(t, func() bool {
		w := f.engine.pool.watches[watchKey{cluster: localCluster, gvr: configMapGVR}]
		return w != nil && w.informer.HasSynced()
	}, wait, tick)
	for i := 0; i < 5; i++ {
		u := cm.DeepCopy()
		u.Object["data"] = map[string]interface{}{"n": string(rune('a' + i))}
		f.update(u)
	}
	require.Eventually(t, func() bool { return r.count() == 1 }, wait, tick)
	time.Sleep(400 * time.Millisecond)
	require.Equal(t, 1, r.count())
	last := r.last().Context["data"].(*unstructured.Unstructured).Object["data"].(map[string]interface{})
	require.Equal(t, "e", last["n"], "the burst fires with its last event")
}

func TestScheduleFiresAndReportsNext(t *testing.T) {
	f := newFixture(t, Options{})
	r := &recorder{}
	o := Owner{Kind: "Application", Namespace: "shop", Name: "shop"}
	require.NoError(t, f.engine.Sync(o, []Trigger{{
		Name: "every-second", Action: r, Source: Source{Schedule: &ScheduleSource{Schedule: "@every 1s"}},
	}}))
	require.Eventually(t, func() bool { return r.count() >= 1 }, wait, tick)
	require.Eventually(t, func() bool {
		st := f.engine.Status(o)
		return len(st) == 1 && st[0].LastResult == ResultSucceeded && st[0].NextFire != nil
	}, wait, tick)
	f.engine.Remove(o)
	n := r.count()
	time.Sleep(1500 * time.Millisecond)
	require.Equal(t, n, r.count(), "a removed schedule stops firing")
}

func TestForbidDropsWhileRunning(t *testing.T) {
	f := newFixture(t, Options{})
	release := make(chan struct{})
	var mu sync.Mutex
	ran := 0
	slow := ActionFunc(func(ctx context.Context, _ Event) error {
		mu.Lock()
		ran++
		mu.Unlock()
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	})
	o := Owner{Kind: "Application", Namespace: "shop", Name: "shop"}
	tr := secretTrigger("on-secret", "shop", slow)
	tr.Concurrency = ConcurrencyForbid
	require.NoError(t, f.engine.Sync(o, []Trigger{tr}))
	f.create(object(secretGVK, "shop", "one", time.Now().Add(time.Second), nil))
	require.Eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return ran == 1 }, wait, tick)
	f.create(object(secretGVK, "shop", "two", time.Now().Add(time.Second), nil))
	require.Eventually(t, func() bool {
		st := f.engine.Status(o)
		return len(st) == 1 && st[0].LastResult == ResultDropped
	}, wait, tick)
	close(release)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, ran)
}

func TestKindNotInstalledWaits(t *testing.T) {
	f := newFixture(t, Options{})
	o := Owner{Kind: "Application", Namespace: "shop", Name: "shop"}
	require.NoError(t, f.engine.Sync(o, []Trigger{{Name: "on-widget", Action: &recorder{},
		Source: Source{Resource: &ResourceSource{APIVersion: "example.com/v1", Kind: "Widget", Namespace: "shop"}}}}))
	st := f.engine.Status(o)
	require.Len(t, st, 1)
	require.Contains(t, st[0].Waiting, "Widget")
	require.Empty(t, f.engine.Watches())
	f.engine.Remove(o)
	require.Empty(t, f.engine.pool.pending)
}

func TestSyncRefuses(t *testing.T) {
	f := newFixture(t, Options{Namespace: "shop"})
	o := Owner{Kind: "Application", Namespace: "shop", Name: "shop"}
	r := &recorder{}
	cases := map[string][]Trigger{
		"no name":         {{Source: Source{Schedule: &ScheduleSource{Schedule: "@hourly"}}, Action: r}},
		"twice":           {secretTrigger("x", "shop", r), secretTrigger("x", "shop", r)},
		"no source":       {{Name: "x", Action: r}},
		"no action":       {{Name: "x", Source: Source{Schedule: &ScheduleSource{Schedule: "@hourly"}}}},
		"bad schedule":    {{Name: "x", Action: r, Source: Source{Schedule: &ScheduleSource{Schedule: "every tuesday"}}}},
		"other namespace": {secretTrigger("x", "elsewhere", r)},
		"bad filter":      {{Name: "x", Action: r, Filter: "$(", Source: Source{Schedule: &ScheduleSource{Schedule: "@hourly"}}}},
	}
	for name, ts := range cases {
		t.Run(name, func(t *testing.T) {
			require.Error(t, f.engine.Sync(o, ts))
		})
	}
	require.Empty(t, f.engine.Status(o), "a refused Sync changes nothing")
}

func TestALabelChangeLeavesSecretDataUnchanged(t *testing.T) {
	creds := object(secretGVK, "shop", "creds", time.Now().Add(-time.Hour),
		map[string]interface{}{"data": map[string]interface{}{"password": "aHVudGVyMg=="}})
	f := newFixture(t, Options{}, creds)
	r := &recorder{}
	o := Owner{Kind: "Application", Namespace: "shop", Name: "shop"}
	tr := secretTrigger("on-secret", "shop", r)
	tr.Filter = `context.changed.data != _|_`
	require.NoError(t, f.engine.Sync(o, []Trigger{tr}))
	require.Eventually(t, func() bool {
		w := f.engine.pool.watches[watchKey{cluster: localCluster, gvr: secretResource}]
		return w != nil && w.informer.HasSynced()
	}, wait, tick)
	for i := 0; i < 3; i++ {
		u := creds.DeepCopy()
		u.SetLabels(map[string]string{"n": string(rune('a' + i))})
		f.update(u)
	}
	time.Sleep(500 * time.Millisecond)
	require.Equal(t, 0, r.count(), "only labels changed")
}

func TestHashingIsIdempotent(t *testing.T) {
	obj := map[string]interface{}{"data": map[string]interface{}{"password": "aHVudGVyMg=="}}
	hashSecretData(obj)
	once := obj["data"].(map[string]interface{})["password"]
	hashSecretData(obj)
	require.Equal(t, once, obj["data"].(map[string]interface{})["password"])
}

func ownerTrigger(name string, events []string, a Action) Trigger {
	return Trigger{Name: name, Source: Source{Owner: &OwnerSource{Kind: "application", Events: events}}, Action: a}
}

func TestEmitFiresOnlyTheOwnersMatchingTriggers(t *testing.T) {
	f := newFixture(t, Options{})
	a, b := Owner{Kind: "Application", Namespace: "a", Name: "app"}, Owner{Kind: "Application", Namespace: "b", Name: "app"}
	onFailed, onHealthy, other := &recorder{}, &recorder{}, &recorder{}
	require.NoError(t, f.engine.Sync(a, []Trigger{
		ownerTrigger("on-failed", []string{"workflowFailed"}, onFailed),
		ownerTrigger("on-healthy", []string{"running"}, onHealthy),
	}))
	require.NoError(t, f.engine.Sync(b, []Trigger{ownerTrigger("on-failed", []string{"workflowFailed"}, other)}))

	f.engine.Emit(a, "application", "workflowFailed", map[string]interface{}{"previous": "runningWorkflow"})
	require.Eventually(t, func() bool { return onFailed.count() == 1 }, 2*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	require.Zero(t, onHealthy.count())
	require.Zero(t, other.count(), "another owner's trigger fired")
	ev := onFailed.last().Context
	require.Equal(t, "application", ev["sourceType"])
	require.Equal(t, "workflowFailed", ev["event"].(OwnerEvent).Type)
	require.Equal(t, "runningWorkflow", ev["data"].(map[string]interface{})["previous"])

	f.engine.Emit(a, "resource", "workflowFailed", nil)
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 1, onFailed.count(), "an event of another kind fired")
}

func TestEmitWithNoEventsListedFiresOnEach(t *testing.T) {
	f := newFixture(t, Options{})
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	r := &recorder{}
	require.NoError(t, f.engine.Sync(o, []Trigger{ownerTrigger("any", nil, r)}))
	f.engine.Emit(o, "application", "unhealthy", nil)
	f.engine.Emit(o, "application", "running", nil)
	require.Eventually(t, func() bool { return r.count() == 2 }, 2*time.Second, 10*time.Millisecond)
}

func TestCooldownDropsFiringsTooSoonAfterTheLast(t *testing.T) {
	f := newFixture(t, Options{})
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	r := &recorder{}
	tr := ownerTrigger("rollback", []string{"workflowFailed"}, r)
	tr.Cooldown = 300 * time.Millisecond
	require.NoError(t, f.engine.Sync(o, []Trigger{tr}))

	f.engine.Emit(o, "application", "workflowFailed", nil)
	require.Eventually(t, func() bool { return r.count() == 1 }, 2*time.Second, 10*time.Millisecond)
	f.engine.Emit(o, "application", "workflowFailed", nil)
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 1, r.count(), "fired inside the cooldown")
	st := f.engine.Status(o)[0]
	require.Equal(t, ResultDropped, st.LastResult)
	require.Contains(t, st.LastError, "cooling down until")

	time.Sleep(300 * time.Millisecond)
	f.engine.Emit(o, "application", "workflowFailed", nil)
	require.Eventually(t, func() bool { return r.count() == 2 }, 2*time.Second, 10*time.Millisecond)
}

func TestOwnerSourceNeedsAKind(t *testing.T) {
	require.ErrorContains(t, Check(Trigger{Name: "x", Source: Source{Owner: &OwnerSource{}}, Action: &recorder{}}), "kind")
	require.ErrorContains(t, Check(Trigger{Name: "x", Source: Source{Owner: &OwnerSource{Kind: "application"},
		Schedule: &ScheduleSource{Schedule: "@every 1m"}}, Action: &recorder{}}), "exactly one")
}

// fakeTarget reports whatever state it is set to, counting its polls.
type fakeTarget struct {
	key string
	mu  *sync.Mutex
	st  *string
	n   *int
	err *error
	who *string // namespace allowed; empty allows every owner
}

func newFakeTarget(key, state string) fakeTarget {
	return fakeTarget{key: key, mu: &sync.Mutex{}, st: &state, n: new(int), err: new(error), who: new(string)}
}

func (f fakeTarget) Key() string { return f.key }
func (f fakeTarget) Poll(context.Context) (PollResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	*f.n++
	if *f.err != nil {
		return PollResult{}, *f.err
	}
	r := PollResult{State: *f.st, Data: map[string]interface{}{"version": *f.st}}
	if ns := *f.who; ns != "" {
		r.Allows = func(o Owner) error {
			if o.Namespace != ns {
				return errors.New("registry does not grant " + o.Namespace)
			}
			return nil
		}
	}
	return r, nil
}
func (f fakeTarget) set(state string) { f.mu.Lock(); *f.st = state; f.mu.Unlock() }
func (f fakeTarget) polls() int       { f.mu.Lock(); defer f.mu.Unlock(); return *f.n }

func pollTrigger(name string, target PollTarget, a Action) Trigger {
	return Trigger{Name: name, Source: Source{Poll: &PollSource{Kind: "helm-repository", Target: target, Interval: 20 * time.Millisecond}}, Action: a}
}

func TestPollFiresOnChangeNotOnFirstSight(t *testing.T) {
	f := newFixture(t, Options{})
	target := newFakeTarget("repo/redis", "1.0.0")
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	r := &recorder{}
	require.NoError(t, f.engine.Sync(o, []Trigger{pollTrigger("chart", target, r)}))

	require.Eventually(t, func() bool { return target.polls() >= 3 }, 2*time.Second, 5*time.Millisecond)
	require.Zero(t, r.count(), "the first poll only records where things stand")
	require.Equal(t, map[string]interface{}{"version": "1.0.0"}, f.engine.Status(o)[0].Observed)

	target.set("1.1.0")
	require.Eventually(t, func() bool { return r.count() == 1 }, 2*time.Second, 5*time.Millisecond)
	ev := r.last().Context
	require.Equal(t, "helm-repository", ev["sourceType"])
	require.Equal(t, "1.1.0", ev["data"].(map[string]interface{})["version"])
	require.Equal(t, "1.0.0", ev["previous"].(map[string]interface{})["version"])
	require.Equal(t, map[string]interface{}{"version": "1.1.0"}, f.engine.Status(o)[0].Observed)
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 1, r.count(), "an unchanged state fires once")
}

func TestOwnersShareOnePoll(t *testing.T) {
	f := newFixture(t, Options{})
	a, b := Owner{Kind: "Application", Namespace: "a", Name: "app"}, Owner{Kind: "Application", Namespace: "b", Name: "app"}
	ta, tb := newFakeTarget("repo/redis", "1.0.0"), newFakeTarget("repo/redis", "1.0.0")
	ra, rb := &recorder{}, &recorder{}
	require.NoError(t, f.engine.Sync(a, []Trigger{pollTrigger("chart", ta, ra)}))
	require.NoError(t, f.engine.Sync(b, []Trigger{pollTrigger("chart", tb, rb)}))
	require.Equal(t, map[string]int{"repo/redis": 2}, f.engine.Polls(), "one poll serving both triggers")
	time.Sleep(100 * time.Millisecond)
	require.Zero(t, tb.polls(), "the second owner's target is never polled")

	ta.set("2.0.0")
	require.Eventually(t, func() bool { return ra.count() == 1 && rb.count() == 1 }, 2*time.Second, 5*time.Millisecond)

	f.engine.Remove(a)
	f.engine.Remove(b)
	require.Empty(t, f.engine.Polls(), "the poll stops with its last trigger")
	// A poll already in flight may still land; after that, none follow.
	n := ta.polls()
	require.Eventually(t, func() bool {
		n2 := ta.polls()
		defer func() { n = n2 }()
		return n2 == n
	}, time.Second, 50*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, n, ta.polls())
}

func TestALateOwnerSeesTheCurrentStateWithoutFiring(t *testing.T) {
	f := newFixture(t, Options{})
	target := newFakeTarget("repo/redis", "1.0.0")
	a, b := Owner{Kind: "Application", Namespace: "a", Name: "app"}, Owner{Kind: "Application", Namespace: "b", Name: "app"}
	ra, rb := &recorder{}, &recorder{}
	require.NoError(t, f.engine.Sync(a, []Trigger{pollTrigger("chart", target, ra)}))
	require.Eventually(t, func() bool { return f.engine.Status(a)[0].Observed != nil }, 2*time.Second, 5*time.Millisecond)
	target.set("1.1.0")
	require.Eventually(t, func() bool { return ra.count() == 1 }, 2*time.Second, 5*time.Millisecond)

	require.NoError(t, f.engine.Sync(b, []Trigger{pollTrigger("chart", target, rb)}))
	require.Equal(t, map[string]interface{}{"version": "1.1.0"}, f.engine.Status(b)[0].Observed)
	time.Sleep(100 * time.Millisecond)
	require.Zero(t, rb.count())
}

func TestAPollMayRefuseAnOwner(t *testing.T) {
	f := newFixture(t, Options{})
	target := newFakeTarget("repo/private", "1.0.0")
	*target.who = "a"
	allowed, refused := Owner{Kind: "Application", Namespace: "a", Name: "app"}, Owner{Kind: "Application", Namespace: "b", Name: "app"}
	ra, rb := &recorder{}, &recorder{}
	require.NoError(t, f.engine.Sync(allowed, []Trigger{pollTrigger("chart", target, ra)}))
	require.NoError(t, f.engine.Sync(refused, []Trigger{pollTrigger("chart", target, rb)}))
	require.Eventually(t, func() bool { return f.engine.Status(refused)[0].Waiting != "" }, 2*time.Second, 5*time.Millisecond)
	require.Contains(t, f.engine.Status(refused)[0].Waiting, "does not grant b")
	require.Nil(t, f.engine.Status(refused)[0].Observed, "a refused owner sees nothing")

	target.set("1.1.0")
	require.Eventually(t, func() bool { return ra.count() == 1 }, 2*time.Second, 5*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	require.Zero(t, rb.count())
}

func TestAFailedPollKeepsTheLastStateAndSaysWhy(t *testing.T) {
	f := newFixture(t, Options{})
	target := newFakeTarget("repo/redis", "1.0.0")
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	r := &recorder{}
	require.NoError(t, f.engine.Sync(o, []Trigger{pollTrigger("chart", target, r)}))
	require.Eventually(t, func() bool { return f.engine.Status(o)[0].Observed != nil }, 2*time.Second, 5*time.Millisecond)

	target.mu.Lock()
	*target.err = errors.New("503 from the registry")
	target.mu.Unlock()
	require.Eventually(t, func() bool { return strings.Contains(f.engine.Status(o)[0].Waiting, "503") }, 2*time.Second, 5*time.Millisecond)
	require.Equal(t, map[string]interface{}{"version": "1.0.0"}, f.engine.Status(o)[0].Observed)

	target.mu.Lock()
	*target.err = nil
	*target.st = "1.0.0"
	target.mu.Unlock()
	require.Eventually(t, func() bool { return f.engine.Status(o)[0].Waiting == "" }, 2*time.Second, 5*time.Millisecond)
	require.Zero(t, r.count(), "recovering at the same state does not fire")
}

func TestPollSourceNeedsATarget(t *testing.T) {
	require.ErrorContains(t, Check(Trigger{Name: "x", Source: Source{Poll: &PollSource{Kind: "oci"}}, Action: &recorder{}}), "target")
}

func TestAPollFiresOnWhatChangedWhileNothingRan(t *testing.T) {
	f := newFixture(t, Options{})
	target := newFakeTarget("repo/redis", "1.1.0")
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	r := &recorder{}
	tr := pollTrigger("chart", target, r)
	// Status recorded 1.0.0 before the restart; 1.1.0 came out meanwhile.
	tr.Recorded = &TriggerStatus{Observed: map[string]interface{}{"version": "1.0.0"}}
	require.NoError(t, f.engine.Sync(o, []Trigger{tr}))

	require.Eventually(t, func() bool { return r.count() == 1 }, 2*time.Second, 5*time.Millisecond)
	ev := r.last().Context
	require.Equal(t, "1.1.0", ev["data"].(map[string]interface{})["version"])
	require.Equal(t, "1.0.0", ev["previous"].(map[string]interface{})["version"])
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 1, r.count())
}

func TestAPollStaysQuietWhenNothingChangedWhileNothingRan(t *testing.T) {
	f := newFixture(t, Options{})
	target := newFakeTarget("repo/redis", "1.0.0")
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	r := &recorder{}
	tr := pollTrigger("chart", target, r)
	// Status stores what was found as strings.
	tr.Recorded = &TriggerStatus{Observed: map[string]interface{}{"version": "1.0.0"}}
	require.NoError(t, f.engine.Sync(o, []Trigger{tr}))
	require.Eventually(t, func() bool { return target.polls() >= 3 }, 2*time.Second, 5*time.Millisecond)
	require.Zero(t, r.count())
}

func TestANewSourceDoesNotFireOnTheOldOnesRecord(t *testing.T) {
	f := newFixture(t, Options{})
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	r := &recorder{}
	require.NoError(t, f.engine.Sync(o, []Trigger{pollTrigger("chart", newFakeTarget("repo/redis", "1.0.0"), r)}))
	require.Eventually(t, func() bool { return len(f.engine.Status(o)[0].Observed) > 0 }, 2*time.Second, 5*time.Millisecond)

	// The trigger now polls another chart; its record is the old chart's.
	other := newFakeTarget("repo/postgres", "15.0.0")
	tr := pollTrigger("chart", other, r)
	tr.Recorded = &TriggerStatus{Observed: map[string]interface{}{"version": "1.0.0"}}
	require.NoError(t, f.engine.Sync(o, []Trigger{tr}))
	require.Eventually(t, func() bool { return other.polls() >= 3 }, 2*time.Second, 5*time.Millisecond)
	require.Zero(t, r.count())
}
