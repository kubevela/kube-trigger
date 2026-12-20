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
	"fmt"
	"reflect"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	rwtypes "github.com/kubevela/kube-trigger/pkg/source/builtin/k8sresourcewatcher/types"
	"github.com/kubevela/kube-trigger/pkg/source/builtin/k8sresourcewatcher/utils"
)

// Input is one event for Evaluate, of the kind the trigger's source makes.
type Input struct {
	Resource *ResourceInput
	Poll     *PollInput
	Owner    *OwnerInput
	// Schedule is the schedule firing.
	Schedule bool
	// KeepSecretData is the engine's Options.KeepSecretData.
	KeepSecretData bool
}

// ResourceInput is a change to one object: New alone for a create, Old alone
// for a delete, both for an update.
type ResourceInput struct {
	Type rwtypes.EventType
	Old  map[string]interface{}
	New  map[string]interface{}
	// Cluster the object is in; empty is the local cluster.
	Cluster string
}

// PollInput is what a poll reported before and now. A nil Previous is the
// first poll, which never fires.
type PollInput struct {
	Previous map[string]interface{}
	Current  map[string]interface{}
	// PreviousState and CurrentState are the polls' PollResult.State, which
	// the engine compares to decide a change. Both empty, the data is compared.
	PreviousState string
	CurrentState  string
	// Key is the shared poll's key, as the event carries it.
	Key string
}

// OwnerInput is an event the owner emits.
type OwnerInput struct {
	Event string
	Data  interface{}
}

// Evaluation is what Evaluate found.
type Evaluation struct {
	// Context is the filter's context, as the engine builds it.
	Context map[string]interface{}
	// Fires is whether the trigger hands its action this event.
	Fires bool
	// Skipped says why the event never reached the filter; empty when it did.
	Skipped string
}

// Evaluate runs t over one event as the engine would, without a cluster: the
// source's own matching, the context the filter reads, and the filter. It
// leaves out what depends on time and load: debounce, cooldown, concurrency.
func Evaluate(ctx context.Context, t Trigger, in Input) (Evaluation, error) {
	f, err := check(t)
	if err != nil {
		return Evaluation{}, err
	}
	given := 0
	for _, b := range []bool{in.Resource != nil, in.Poll != nil, in.Owner != nil, in.Schedule} {
		if b {
			given++
		}
	}
	if given != 1 {
		return Evaluation{}, fmt.Errorf("trigger %s: give one event: a resource change, a poll, an owner event or the schedule", t.Name)
	}
	var res Evaluation
	switch src := t.Source; {
	case src.Resource != nil:
		if in.Resource == nil {
			return Evaluation{}, fmt.Errorf("trigger %s watches resources: give a resource change", t.Name)
		}
		res, err = evaluateResource(t, *src.Resource, *in.Resource, in.KeepSecretData)
	case src.Poll != nil:
		if in.Poll == nil {
			return Evaluation{}, fmt.Errorf("trigger %s polls %s: give a poll", t.Name, src.Poll.Kind)
		}
		res = evaluatePoll(*src.Poll, *in.Poll)
	case src.Owner != nil:
		if in.Owner == nil {
			return Evaluation{}, fmt.Errorf("trigger %s fires on %s events: give an owner event", t.Name, src.Owner.Kind)
		}
		res = evaluateOwner(*src.Owner, *in.Owner)
	case src.Schedule != nil:
		if !in.Schedule {
			return Evaluation{}, fmt.Errorf("trigger %s runs on a schedule: give the schedule", t.Name)
		}
		res = Evaluation{Context: cronContext(CronEvent{Schedule: src.Schedule.Schedule, TimeZone: src.Schedule.TimeZone,
			TimeFired: metav1.Now()})}
	}
	if err != nil || res.Skipped != "" {
		return res, err
	}
	if res.Fires, err = f.match(ctx, res.Context); err != nil {
		return res, fmt.Errorf("trigger %s: filter: %w", t.Name, err)
	}
	return res, nil
}

func evaluateResource(t Trigger, src ResourceSource, in ResourceInput, keepSecrets bool) (Evaluation, error) {
	cached := func(obj map[string]interface{}) (*unstructured.Unstructured, error) {
		if obj == nil {
			return nil, nil
		}
		u := (&unstructured.Unstructured{Object: obj}).DeepCopy()
		gvr := schema.GroupVersionResource{}
		if u.GetAPIVersion() == "v1" && u.GetKind() == "Secret" {
			gvr = secretResource
		}
		if _, err := cacheTransform(gvr, keepSecrets)(u); err != nil {
			return nil, err
		}
		return u, nil
	}
	old, err := cached(in.Old)
	if err != nil {
		return Evaluation{}, err
	}
	obj, err := cached(in.New)
	if err != nil {
		return Evaluation{}, err
	}
	var changed map[string]interface{}
	switch in.Type {
	case rwtypes.EventTypeCreate:
		if obj == nil {
			return Evaluation{}, fmt.Errorf("trigger %s: a create needs the new object", t.Name)
		}
	case rwtypes.EventTypeUpdate:
		if old == nil || obj == nil {
			return Evaluation{}, fmt.Errorf("trigger %s: an update needs the old and new objects", t.Name)
		}
		if changed, err = utils.MergePatch(old, obj); err != nil {
			return Evaluation{}, err
		}
	case rwtypes.EventTypeDelete:
		if obj == nil {
			obj = old
		}
		if obj == nil {
			return Evaluation{}, fmt.Errorf("trigger %s: a delete needs the old object", t.Name)
		}
	default:
		return Evaluation{}, fmt.Errorf("trigger %s: event type %q is not create, update or delete", t.Name, in.Type)
	}
	if obj.GetAPIVersion() != src.APIVersion || obj.GetKind() != src.Kind {
		return Evaluation{Skipped: fmt.Sprintf("the source watches %s %s, not %s %s",
			src.APIVersion, src.Kind, obj.GetAPIVersion(), obj.GetKind())}, nil
	}
	cluster := in.Cluster
	if cluster == "" {
		cluster = localCluster
	}
	if src.Namespace != "" && obj.GetNamespace() != src.Namespace {
		return Evaluation{Skipped: fmt.Sprintf("the source watches namespace %s only", src.Namespace)}, nil
	}
	// The engine fires on a create only for objects made after the trigger;
	// an event given here is one that happened.
	var s *subscription
	for _, sub := range newSubscriptions(&trigger{}, src, time.Time{}) {
		if sub.cluster == cluster {
			s = sub
		}
	}
	if s == nil {
		return Evaluation{Skipped: fmt.Sprintf("the source does not watch cluster %s", cluster)}, nil
	}
	if obj.GetCreationTimestamp().Time.IsZero() {
		obj.SetCreationTimestamp(metav1.Now())
	}
	if !s.matches(in.Type, obj) {
		return Evaluation{Skipped: "the source's name, labels or events leave it out"}, nil
	}
	return Evaluation{Context: watchContext(in.Type, cluster, obj, changed)}, nil
}

func evaluatePoll(src PollSource, in PollInput) Evaluation {
	c := pollContext(src.Kind, in.Key, in.Previous, in.Current)
	switch {
	case in.Previous == nil:
		return Evaluation{Context: c, Skipped: "the first poll is the baseline"}
	case in.PreviousState != "" || in.CurrentState != "":
		if in.PreviousState == in.CurrentState {
			return Evaluation{Context: c, Skipped: "the poll reported no change"}
		}
	case reflect.DeepEqual(in.Previous, in.Current):
		return Evaluation{Context: c, Skipped: "the poll reported no change"}
	}
	return Evaluation{Context: c}
}

func evaluateOwner(src OwnerSource, in OwnerInput) Evaluation {
	if !src.fires(in.Event) {
		return Evaluation{Skipped: fmt.Sprintf("the source fires on %v only", src.Events)}
	}
	return Evaluation{Context: ownerContext(src.Kind, in.Event, in.Data)}
}

func (s OwnerSource) fires(event string) bool {
	if len(s.Events) == 0 {
		return true
	}
	for _, e := range s.Events {
		if e == event {
			return true
		}
	}
	return false
}

func watchContext(typ rwtypes.EventType, cluster string, obj metav1.Object, changed map[string]interface{}) map[string]interface{} {
	c := map[string]interface{}{
		"sourceType": SourceTypeResourceWatcher,
		"event":      rwtypes.Event{Type: typ, Cluster: cluster},
		"data":       obj,
		"timestamp":  time.Now().Format(time.RFC3339),
	}
	if changed != nil {
		c["changed"] = changed
	}
	return c
}

func pollContext(kind, key string, previous, data map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{
		"sourceType": kind,
		"event":      PollEvent{Type: "changed", Key: key},
		"data":       data,
		"previous":   previous,
		"timestamp":  time.Now().Format(time.RFC3339),
	}
}

func ownerContext(kind, event string, data interface{}) map[string]interface{} {
	return map[string]interface{}{
		"sourceType": kind,
		"event":      OwnerEvent{Type: event},
		"data":       data,
		"timestamp":  time.Now().Format(time.RFC3339),
	}
}

func cronContext(ev CronEvent) map[string]interface{} {
	return map[string]interface{}{
		"sourceType": SourceTypeCron,
		"event":      ev,
		"data":       ev,
		"timestamp":  ev.TimeFired.Format(time.RFC3339),
	}
}
