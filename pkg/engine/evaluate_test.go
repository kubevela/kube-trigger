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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	rwtypes "github.com/kubevela/kube-trigger/pkg/source/builtin/k8sresourcewatcher/types"
)

func secretObject(password string, labels map[string]string) map[string]interface{} {
	u := object(secretGVK, "shop", "creds", time.Now().Add(-time.Hour),
		map[string]interface{}{"data": map[string]interface{}{"password": password}})
	u.SetLabels(labels)
	return u.Object
}

func TestEvaluateAResourceUpdate(t *testing.T) {
	tr := secretTrigger("on-secret", "shop", &recorder{})
	tr.Filter = `context.changed.data != _|_`
	cases := map[string]struct {
		in    Input
		fires bool
	}{
		"rotating the value fires": {
			in: Input{Resource: &ResourceInput{Type: rwtypes.EventTypeUpdate,
				Old: secretObject("c3RhcnQ=", nil), New: secretObject("bmV3", nil)}},
			fires: true,
		},
		"a label change does not": {
			in: Input{Resource: &ResourceInput{Type: rwtypes.EventTypeUpdate,
				Old: secretObject("c3RhcnQ=", nil), New: secretObject("c3RhcnQ=", map[string]string{"x": "y"})}},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			res, err := Evaluate(context.Background(), tr, c.in)
			require.NoError(t, err)
			require.Equal(t, c.fires, res.Fires)
		})
	}
}

func TestEvaluateHashesSecretValuesAsTheWatchDoes(t *testing.T) {
	tr := secretTrigger("on-secret", "shop", &recorder{})
	res, err := Evaluate(context.Background(), tr, Input{Resource: &ResourceInput{Type: rwtypes.EventTypeUpdate,
		Old: secretObject("c3RhcnQ=", nil), New: secretObject("bmV3", nil)}})
	require.NoError(t, err)
	data := res.Context["data"].(*unstructured.Unstructured).Object["data"].(map[string]interface{})
	require.True(t, strings.HasPrefix(data["password"].(string), hashedPrefix))
	changed := res.Context["changed"].(map[string]interface{})["data"].(map[string]interface{})
	require.True(t, strings.HasPrefix(changed["password"].(string), hashedPrefix), "changed holds the hash too")

	keep, err := Evaluate(context.Background(), tr, Input{KeepSecretData: true, Resource: &ResourceInput{
		Type: rwtypes.EventTypeUpdate, Old: secretObject("c3RhcnQ=", nil), New: secretObject("bmV3", nil)}})
	require.NoError(t, err)
	require.Equal(t, "bmV3", keep.Context["data"].(*unstructured.Unstructured).Object["data"].(map[string]interface{})["password"])
}

func TestEvaluateMatchesTheSourceFirst(t *testing.T) {
	named := secretTrigger("on-db", "shop", &recorder{})
	named.Source.Resource.Name = "db"
	labelled := secretTrigger("on-tier", "shop", &recorder{})
	labelled.Source.Resource.MatchingLabels = map[string]string{"tier": "db"}
	deletes := secretTrigger("on-delete", "shop", &recorder{})
	deletes.Source.Resource.Events = []rwtypes.EventType{rwtypes.EventTypeDelete}
	update := Input{Resource: &ResourceInput{Type: rwtypes.EventTypeUpdate,
		Old: secretObject("c3RhcnQ=", nil), New: secretObject("bmV3", nil)}}

	for _, tr := range []Trigger{named, labelled, deletes} {
		res, err := Evaluate(context.Background(), tr, update)
		require.NoError(t, err)
		require.False(t, res.Fires, tr.Name)
		require.NotEmpty(t, res.Skipped, tr.Name)
	}
}

func TestEvaluateAPoll(t *testing.T) {
	tr := pollTrigger("new-chart", newFakeTarget("repo", "1.0.0"), &recorder{})
	tr.Filter = `context.data.version != context.previous.version`
	res, err := Evaluate(context.Background(), tr, Input{Poll: &PollInput{
		Previous: map[string]interface{}{"version": "1.0.0"}, Current: map[string]interface{}{"version": "1.1.0"}}})
	require.NoError(t, err)
	require.True(t, res.Fires)
	require.Equal(t, "1.0.0", res.Context["previous"].(map[string]interface{})["version"])

	same, err := Evaluate(context.Background(), tr, Input{Poll: &PollInput{
		Previous: map[string]interface{}{"version": "1.1.0"}, Current: map[string]interface{}{"version": "1.1.0"}}})
	require.NoError(t, err)
	require.False(t, same.Fires, "an unchanged result never reaches the filter")
}

func TestEvaluateAnOwnerEvent(t *testing.T) {
	tr := ownerTrigger("on-suspend", []string{"workflowSuspending"}, &recorder{})
	res, err := Evaluate(context.Background(), tr, Input{Owner: &OwnerInput{Event: "workflowSuspending",
		Data: map[string]interface{}{"phase": "workflowSuspending"}}})
	require.NoError(t, err)
	require.True(t, res.Fires)
	other, err := Evaluate(context.Background(), tr, Input{Owner: &OwnerInput{Event: "running"}})
	require.NoError(t, err)
	require.False(t, other.Fires)
}

func TestEvaluateASchedule(t *testing.T) {
	tr := Trigger{Name: "nightly", Source: Source{Schedule: &ScheduleSource{Schedule: "0 2 * * *"}}, Action: &recorder{}}
	res, err := Evaluate(context.Background(), tr, Input{Schedule: true})
	require.NoError(t, err)
	require.True(t, res.Fires)
	require.Equal(t, SourceTypeCron, res.Context["sourceType"])
}

func TestEvaluateRefuses(t *testing.T) {
	tr := secretTrigger("on-secret", "shop", &recorder{})
	_, err := Evaluate(context.Background(), tr, Input{Poll: &PollInput{}})
	require.ErrorContains(t, err, "watches resources")
	_, err = Evaluate(context.Background(), tr, Input{})
	require.ErrorContains(t, err, "one event")
	tr.Filter = `context.data.(`
	_, err = Evaluate(context.Background(), tr, Input{Resource: &ResourceInput{Type: rwtypes.EventTypeCreate,
		New: secretObject("bmV3", nil)}})
	require.ErrorContains(t, err, "filter")
}

// What Evaluate builds is what the running engine fires with.
func TestEvaluateBuildsTheContextTheEngineFiresWith(t *testing.T) {
	creds := object(secretGVK, "shop", "creds", time.Now().Add(-time.Hour),
		map[string]interface{}{"data": map[string]interface{}{"password": "c3RhcnQ="}})
	f := newFixture(t, Options{}, creds)
	r := &recorder{}
	tr := secretTrigger("on-secret", "shop", r)
	tr.Filter = `context.changed.data != _|_`
	require.NoError(t, f.engine.Sync(Owner{Kind: "Application", Namespace: "shop", Name: "shop"}, []Trigger{tr}))
	require.Eventually(t, func() bool {
		w := f.engine.pool.watches[watchKey{cluster: localCluster, gvr: secretResource}]
		return w != nil && w.informer.HasSynced()
	}, wait, tick)
	rotated := creds.DeepCopy()
	rotated.Object["data"] = map[string]interface{}{"password": "bmV3"}
	f.update(rotated)
	require.Eventually(t, func() bool { return r.count() == 1 }, wait, tick)

	res, err := Evaluate(context.Background(), tr, Input{Resource: &ResourceInput{Type: rwtypes.EventTypeUpdate,
		Old: creds.Object, New: rotated.Object}})
	require.NoError(t, err)
	live := r.last().Context
	for _, k := range []string{"sourceType", "event", "changed"} {
		require.Equal(t, live[k], res.Context[k], k)
	}
	require.Equal(t, live["data"].(*unstructured.Unstructured).Object["data"],
		res.Context["data"].(*unstructured.Unstructured).Object["data"])
}

func TestEvaluateAPollComparesStates(t *testing.T) {
	tr := pollTrigger("new-digest", newFakeTarget("repo", "1.0.0"), &recorder{})
	data := map[string]interface{}{"tag": "latest"}
	moved, err := Evaluate(context.Background(), tr, Input{Poll: &PollInput{
		Previous: data, Current: data, PreviousState: "sha256:a", CurrentState: "sha256:b"}})
	require.NoError(t, err)
	require.True(t, moved.Fires, "the state moved though the data did not")

	same, err := Evaluate(context.Background(), tr, Input{Poll: &PollInput{
		Previous: map[string]interface{}{"seen": "1"}, Current: map[string]interface{}{"seen": "2"},
		PreviousState: "sha256:a", CurrentState: "sha256:a"}})
	require.NoError(t, err)
	require.False(t, same.Fires, "the state held though the data changed")
}

func TestEvaluateEveryResourceBranch(t *testing.T) {
	tr := secretTrigger("on-secret", "shop", &recorder{})
	other := object(configMapGVK, "shop", "cfg", time.Now(), nil).Object
	elsewhere := object(secretGVK, "elsewhere", "creds", time.Now(), nil).Object
	undated := object(secretGVK, "shop", "creds", time.Time{}, nil).Object
	remote := secretTrigger("on-prod", "shop", &recorder{})
	remote.Source.Resource.Clusters = []string{"prod"}
	cases := map[string]struct {
		tr      Trigger
		in      ResourceInput
		err     string
		skipped bool
		fires   bool
	}{
		"a create with no object":         {tr: tr, in: ResourceInput{Type: rwtypes.EventTypeCreate}, err: "a create needs"},
		"an update with one object":       {tr: tr, in: ResourceInput{Type: rwtypes.EventTypeUpdate, New: secretObject("a", nil)}, err: "an update needs"},
		"a delete with no object":         {tr: tr, in: ResourceInput{Type: rwtypes.EventTypeDelete}, err: "a delete needs"},
		"an unknown event":                {tr: tr, in: ResourceInput{Type: "patch", New: secretObject("a", nil)}, err: "not create, update or delete"},
		"a delete of the old object":      {tr: tr, in: ResourceInput{Type: rwtypes.EventTypeDelete, Old: secretObject("a", nil)}, fires: true},
		"another kind":                    {tr: tr, in: ResourceInput{Type: rwtypes.EventTypeCreate, New: other}, skipped: true},
		"another namespace":               {tr: tr, in: ResourceInput{Type: rwtypes.EventTypeCreate, New: elsewhere}, skipped: true},
		"a cluster the source skips":      {tr: remote, in: ResourceInput{Type: rwtypes.EventTypeCreate, New: secretObject("a", nil)}, skipped: true},
		"the cluster the source names":    {tr: remote, in: ResourceInput{Type: rwtypes.EventTypeCreate, New: secretObject("a", nil), Cluster: "prod"}, fires: true},
		"an object with no creation time": {tr: tr, in: ResourceInput{Type: rwtypes.EventTypeCreate, New: undated}, fires: true},
	}
	for name, c := range cases {
		in := c.in
		res, err := Evaluate(context.Background(), c.tr, Input{Resource: &in})
		if c.err != "" {
			require.ErrorContains(t, err, c.err, name)
			continue
		}
		require.NoError(t, err, name)
		require.Equal(t, c.skipped, res.Skipped != "", name)
		require.Equal(t, c.fires, res.Fires, name)
	}
}

func TestEvaluateNeedsTheEventItsSourceMakes(t *testing.T) {
	poll := pollTrigger("p", newFakeTarget("repo", "1"), &recorder{})
	owner := ownerTrigger("o", nil, &recorder{})
	schedule := Trigger{Name: "s", Action: &recorder{}, Source: Source{Schedule: &ScheduleSource{Schedule: "@hourly"}}}
	_, err := Evaluate(context.Background(), poll, Input{Schedule: true})
	require.ErrorContains(t, err, "give a poll")
	_, err = Evaluate(context.Background(), owner, Input{Schedule: true})
	require.ErrorContains(t, err, "give an owner event")
	_, err = Evaluate(context.Background(), schedule, Input{Owner: &OwnerInput{Event: "running"}})
	require.ErrorContains(t, err, "give the schedule")

	first, err := Evaluate(context.Background(), poll, Input{Poll: &PollInput{Current: map[string]interface{}{"v": "1"}}})
	require.NoError(t, err)
	require.False(t, first.Fires, "the first poll is the baseline")

	owner.Filter = `$(context.data.spec.replicas > 1)`
	_, err = Evaluate(context.Background(), owner, Input{Owner: &OwnerInput{Event: "running", Data: map[string]interface{}{}}})
	require.ErrorContains(t, err, "filter")
}
