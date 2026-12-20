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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHistoryKeepsTheLastFiringsNewestFirst(t *testing.T) {
	f := newFixture(t, Options{})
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
		want := i + 1
		require.Eventually(t, func() bool {
			return len(f.engine.Status(o)[0].History) == min(want, HistoryLength)
		}, wait, tick)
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
