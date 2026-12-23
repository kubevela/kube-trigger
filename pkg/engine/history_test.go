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
)

func TestHistoryKeepsTheLastFiringsNewestFirst(t *testing.T) {
	var recorded atomic.Int32
	f := newFixture(t, Options{OnFiring: func(Owner, string, Firing) { recorded.Add(1) }})
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	n := 0
	fail := ActionFunc(func(context.Context, Event) error {
		n++
		if n%2 == 0 {
			return errors.New("no luck")
		}
		return nil
	})
	require.NoError(t, f.engine.Sync(o, []Trigger{ownerTrigger("on-phase", nil, fail)}))
	for i := 0; i < HistoryLength+2; i++ {
		f.engine.Emit(o, "application", "running", nil)
		// History stops growing at HistoryLength, so wait on each firing recorded.
		want := int32(i + 1)
		require.Eventually(t, func() bool { return recorded.Load() == want }, wait, tick)
	}
	h := f.engine.Status(o)[0].History
	require.Len(t, h, HistoryLength)
	// Seven firings: the last, the seventh, succeeded; the sixth failed.
	require.Equal(t, ResultSucceeded, h[0].Result)
	require.Equal(t, ResultFailed, h[1].Result)
	require.Equal(t, "no luck", h[1].Error)
	require.False(t, h[0].Time.Before(h[1].Time))
}

func TestHistoryRecordsADrop(t *testing.T) {
	f := newFixture(t, Options{})
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	tr := ownerTrigger("on-phase", nil, ActionFunc(func(context.Context, Event) error { return nil }))
	tr.Cooldown = time.Hour
	require.NoError(t, f.engine.Sync(o, []Trigger{tr}))
	f.engine.Emit(o, "application", "running", nil)
	require.Eventually(t, func() bool { return len(f.engine.Status(o)[0].History) == 1 }, wait, tick)
	f.engine.Emit(o, "application", "running", nil)
	require.Eventually(t, func() bool { return len(f.engine.Status(o)[0].History) == 2 }, wait, tick)
	h := f.engine.Status(o)[0].History
	require.Equal(t, ResultDropped, h[0].Result)
	require.Contains(t, h[0].Error, "cooling down")
	require.Equal(t, ResultSucceeded, h[1].Result)
}

func TestStatusHistoryIsACopy(t *testing.T) {
	f := newFixture(t, Options{})
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	require.NoError(t, f.engine.Sync(o, []Trigger{ownerTrigger("on-phase", nil, ActionFunc(func(context.Context, Event) error { return nil }))}))
	f.engine.Emit(o, "application", "running", nil)
	require.Eventually(t, func() bool { return len(f.engine.Status(o)[0].History) == 1 }, wait, tick)
	h := f.engine.Status(o)[0].History
	h[0].Result = "changed"
	require.Equal(t, ResultSucceeded, f.engine.Status(o)[0].History[0].Result)
}

func TestOnFiringReportsEachFiringOnce(t *testing.T) {
	var mu sync.Mutex
	var got []Firing
	f := newFixture(t, Options{OnFiring: func(_ Owner, name string, fr Firing) {
		mu.Lock()
		defer mu.Unlock()
		if name == "on-phase" {
			got = append(got, fr)
		}
	}})
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	tr := ownerTrigger("on-phase", nil, ActionFunc(func(context.Context, Event) error { return nil }))
	tr.Cooldown = time.Hour
	require.NoError(t, f.engine.Sync(o, []Trigger{tr}))
	f.engine.Emit(o, "application", "running", nil)
	require.Eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(got) == 1 }, wait, tick)
	f.engine.Emit(o, "application", "running", nil)
	require.Eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(got) == 2 }, wait, tick)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []Result{ResultSucceeded, ResultDropped}, []Result{got[0].Result, got[1].Result})
}

func TestATriggerStartsFromWhatItsOwnerRecorded(t *testing.T) {
	f := newFixture(t, Options{})
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	fired := time.Now().Add(-time.Minute).Truncate(time.Second)
	tr := ownerTrigger("on-phase", nil, ActionFunc(func(context.Context, Event) error { return nil }))
	tr.Cooldown = time.Hour
	tr.Recorded = &TriggerStatus{
		LastFired: &fired, LastResult: ResultFailed, LastError: "no luck",
		Observed: map[string]interface{}{"tag": "1.4.0"},
		History:  []Firing{{Time: fired, Result: ResultFailed, Error: "no luck"}},
		NextFire: &fired, Waiting: "stale",
	}
	require.NoError(t, f.engine.Sync(o, []Trigger{tr}))

	st := f.engine.Status(o)[0]
	require.Equal(t, "on-phase", st.Name)
	require.Equal(t, fired, *st.LastFired)
	require.Equal(t, ResultFailed, st.LastResult)
	require.Equal(t, "no luck", st.LastError)
	require.Equal(t, map[string]interface{}{"tag": "1.4.0"}, st.Observed)
	require.Len(t, st.History, 1)
	require.Nil(t, st.NextFire, "the engine works out the next run itself")
	require.Empty(t, st.Waiting, "the engine works out what it waits on itself")

	// The cooldown runs from the recorded firing, not from the restart.
	f.engine.Emit(o, "application", "running", nil)
	require.Eventually(t, func() bool { return len(f.engine.Status(o)[0].History) == 2 }, wait, tick)
	require.Equal(t, ResultDropped, f.engine.Status(o)[0].History[0].Result)
}

func TestARecordIsReadOnlyWhenTheTriggerIsMade(t *testing.T) {
	f := newFixture(t, Options{})
	o := Owner{Kind: "Application", Namespace: "a", Name: "app"}
	tr := ownerTrigger("on-phase", nil, ActionFunc(func(context.Context, Event) error { return nil }))
	require.NoError(t, f.engine.Sync(o, []Trigger{tr}))
	f.engine.Emit(o, "application", "running", nil)
	require.Eventually(t, func() bool { return len(f.engine.Status(o)[0].History) == 1 }, wait, tick)

	// A status written before that firing must not wind the trigger back.
	tr.Recorded = &TriggerStatus{LastResult: ResultFailed}
	require.NoError(t, f.engine.Sync(o, []Trigger{tr}))
	st := f.engine.Status(o)[0]
	require.Equal(t, ResultSucceeded, st.LastResult)
	require.Len(t, st.History, 1)
}
