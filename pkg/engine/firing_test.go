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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	rwtypes "github.com/kubevela/kube-trigger/pkg/source/builtin/k8sresourcewatcher/types"
)

func (e *Engine) triggerOf(o Owner, name string) *trigger {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.owners[o.String()][name]
}

func TestAStoppedTriggerDropsWhatWasQueued(t *testing.T) {
	f := newFixture(t, Options{})
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	r := &recorder{}
	require.NoError(t, f.engine.Sync(o, []Trigger{ownerTrigger("on-phase", nil, r)}))
	tr := f.engine.triggerOf(o, "on-phase")
	f.engine.Remove(o)

	// A firing queued before the removal reaches fire after it.
	f.engine.fire(context.Background(), tr, ownerContext("application", "running", nil))
	time.Sleep(100 * time.Millisecond)
	require.Zero(t, r.count())
}

func TestAReplacedTriggerDropsWhatWasQueued(t *testing.T) {
	f := newFixture(t, Options{})
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	r := &recorder{}
	require.NoError(t, f.engine.Sync(o, []Trigger{ownerTrigger("on-phase", nil, r)}))
	old := f.engine.triggerOf(o, "on-phase")
	require.NoError(t, f.engine.Sync(o, []Trigger{ownerTrigger("on-phase", []string{"deleting"}, r)}))

	f.engine.fire(context.Background(), old, ownerContext("application", "running", nil))
	time.Sleep(100 * time.Millisecond)
	require.Zero(t, r.count())
}

func TestARetriedActionRecordsOneResult(t *testing.T) {
	var runs atomic.Int32
	f := newFixture(t, Options{RetryFailed: true, MaxRetries: 2, RetryDelay: 10 * time.Millisecond})
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	fail := ActionFunc(func(context.Context, Event) error { runs.Add(1); return errors.New("no luck") })
	require.NoError(t, f.engine.Sync(o, []Trigger{ownerTrigger("on-phase", nil, fail)}))
	f.engine.Emit(o, "application", "running", nil)

	require.Eventually(t, func() bool { return runs.Load() == 3 }, 5*time.Second, 5*time.Millisecond, "the first run and two retries")
	time.Sleep(200 * time.Millisecond)
	require.EqualValues(t, 3, runs.Load())
	st := f.engine.Status(o)[0]
	require.Len(t, st.History, 1)
	require.Equal(t, ResultFailed, st.History[0].Result)
	tr := f.engine.triggerOf(o, "on-phase")
	tr.mu.Lock()
	defer tr.mu.Unlock()
	require.Zero(t, tr.running)
}

func TestARetryKeepsForbidClosed(t *testing.T) {
	var runs atomic.Int32
	f := newFixture(t, Options{RetryFailed: true, MaxRetries: 3, RetryDelay: 50 * time.Millisecond})
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	fail := ActionFunc(func(context.Context, Event) error { runs.Add(1); return errors.New("no luck") })
	tr := ownerTrigger("on-phase", nil, fail)
	tr.Concurrency = ConcurrencyForbid
	require.NoError(t, f.engine.Sync(o, []Trigger{tr}))
	f.engine.Emit(o, "application", "running", nil)
	require.Eventually(t, func() bool { return runs.Load() == 1 }, 2*time.Second, 5*time.Millisecond)

	// Between retries the firing still runs, so Forbid drops a second event.
	f.engine.Emit(o, "application", "running", nil)
	require.Eventually(t, func() bool {
		h := f.engine.Status(o)[0].History
		return len(h) > 0 && h[0].Result == ResultDropped
	}, 2*time.Second, 5*time.Millisecond)
}

func TestZeroRetriesRunsOnce(t *testing.T) {
	var runs atomic.Int32
	f := newFixture(t, Options{RetryFailed: true, MaxRetries: 0, RetryDelay: 10 * time.Millisecond})
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	fail := ActionFunc(func(context.Context, Event) error { runs.Add(1); return errors.New("no luck") })
	require.NoError(t, f.engine.Sync(o, []Trigger{ownerTrigger("on-phase", nil, fail)}))
	f.engine.Emit(o, "application", "running", nil)
	require.Eventually(t, func() bool { return len(f.engine.Status(o)[0].History) == 1 }, 2*time.Second, 5*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	require.EqualValues(t, 1, runs.Load())
}

func TestANegativeRetryIntervalIsTheDefault(t *testing.T) {
	o := Options{RetryInterval: -time.Second}
	o.defaults()
	require.Equal(t, 30*time.Second, o.RetryInterval)
}

// changes counts OnChange calls for one owner.
type changes struct {
	mu sync.Mutex
	n  int
}

func (c *changes) on(Owner) { c.mu.Lock(); c.n++; c.mu.Unlock() }
func (c *changes) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

func TestAFiringIsReportedWhenItStartsNotOnlyWhenItEnds(t *testing.T) {
	c := &changes{}
	f := newFixture(t, Options{OnChange: c.on})
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	block := ActionFunc(func(context.Context, Event) error { <-release; return nil })
	require.NoError(t, f.engine.Sync(o, []Trigger{ownerTrigger("on-phase", nil, block)}))
	before := c.count()
	f.engine.Emit(o, "application", "running", nil)
	require.Eventually(t, func() bool {
		return c.count() > before && f.engine.Status(o)[0].LastFired != nil
	}, 2*time.Second, 5*time.Millisecond)
}

func TestAPollIsReportedWhenItOnlySetsTheBaseline(t *testing.T) {
	c := &changes{}
	f := newFixture(t, Options{OnChange: c.on})
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	require.NoError(t, f.engine.Sync(o, []Trigger{pollTrigger("chart", newFakeTarget("repo/redis", "1.0.0"), &recorder{})}))
	require.Eventually(t, func() bool { return c.count() > 0 }, 2*time.Second, 5*time.Millisecond)
	require.NotEmpty(t, f.engine.Status(o)[0].Observed)
}

func TestALateOwnerFiresOnWhatChangedWhileNothingRan(t *testing.T) {
	f := newFixture(t, Options{})
	target := newFakeTarget("repo/redis", "1.1.0")
	a := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	require.NoError(t, f.engine.Sync(a, []Trigger{pollTrigger("chart", target, &recorder{})}))
	require.Eventually(t, func() bool { return len(f.engine.Status(a)[0].Observed) > 0 }, 2*time.Second, 5*time.Millisecond)

	// The poll is already known when this owner's trigger joins it.
	b := Owner{Kind: "Application", Namespace: "b", Name: "app"}
	rb := &recorder{}
	tr := pollTrigger("chart", target, rb)
	tr.Recorded = &TriggerStatus{Observed: map[string]interface{}{"version": "1.0.0"}}
	require.NoError(t, f.engine.Sync(b, []Trigger{tr}))
	require.Eventually(t, func() bool { return rb.count() == 1 }, 2*time.Second, 5*time.Millisecond)
}

func TestAFasterSubscriberWakesASlowPoll(t *testing.T) {
	f := newFixture(t, Options{})
	target := newFakeTarget("repo/redis", "1.0.0")
	a := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	slow := pollTrigger("chart", target, &recorder{})
	slow.Source.Poll.Interval = time.Hour
	require.NoError(t, f.engine.Sync(a, []Trigger{slow}))
	require.Eventually(t, func() bool { return target.polls() == 1 }, 2*time.Second, 5*time.Millisecond)

	b := Owner{Kind: "Application", Namespace: "b", Name: "app"}
	rb := &recorder{}
	require.NoError(t, f.engine.Sync(b, []Trigger{pollTrigger("chart", target, rb)}))
	target.set("1.1.0")
	require.Eventually(t, func() bool { return rb.count() == 1 }, 2*time.Second, 5*time.Millisecond)
}

func TestStatusObservedIsACopy(t *testing.T) {
	f := newFixture(t, Options{})
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	require.NoError(t, f.engine.Sync(o, []Trigger{pollTrigger("chart", newFakeTarget("repo/redis", "1.0.0"), &recorder{})}))
	require.Eventually(t, func() bool { return len(f.engine.Status(o)[0].Observed) > 0 }, 2*time.Second, 5*time.Millisecond)
	f.engine.Status(o)[0].Observed["version"] = "changed"
	require.Equal(t, "1.0.0", f.engine.Status(o)[0].Observed["version"])
}

func TestCheckRefusesWhatCanNeverFire(t *testing.T) {
	noop := ActionFunc(func(context.Context, Event) error { return nil })
	watch := func(mod func(*Trigger)) Trigger {
		t := Trigger{Name: "x", Source: Source{Resource: &ResourceSource{APIVersion: "v1", Kind: "Secret"}}, Action: noop}
		mod(&t)
		return t
	}
	for name, tr := range map[string]Trigger{
		"an unknown event":       watch(func(t *Trigger) { t.Source.Resource.Events = []rwtypes.EventType{"updated"} }),
		"an unknown concurrency": watch(func(t *Trigger) { t.Concurrency = "Replace" }),
		"a negative debounce":    watch(func(t *Trigger) { t.Debounce = -time.Second }),
		"a negative cooldown":    watch(func(t *Trigger) { t.Cooldown = -time.Second }),
		"a poll with no kind": {Name: "x", Action: noop, Source: Source{Poll: &PollSource{
			Target: newFakeTarget("repo/redis", "1.0.0")}}},
	} {
		require.Error(t, Check(tr), name)
	}
	require.NoError(t, Check(watch(func(t *Trigger) { t.Source.Resource.Events = []rwtypes.EventType{"create", "update", "delete"} })))
}

// A serial trigger runs its actions in the order its events came, however
// many dispatch workers filter them.
func TestASerialTriggerKeepsTheOrderOfItsEvents(t *testing.T) {
	f := newFixture(t, Options{DispatchWorkers: 8})
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	var mu sync.Mutex
	var got []int
	record := ActionFunc(func(_ context.Context, ev Event) error {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, ev.Context["data"].(map[string]interface{})["n"].(int))
		return nil
	})
	tr := ownerTrigger("ordered", nil, record)
	tr.Filter = `context.data.n >= 0`
	require.NoError(t, f.engine.Sync(o, []Trigger{tr}))
	const events = 200
	for n := 0; n < events; n++ {
		f.engine.Emit(o, "application", "running", map[string]interface{}{"n": n})
	}
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == events
	}, 10*time.Second, 10*time.Millisecond)
	for n := range got {
		require.Equal(t, n, got[n], "event %d ran out of order", n)
	}
}
