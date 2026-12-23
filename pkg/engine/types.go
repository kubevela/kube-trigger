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

// Package engine runs triggers for many owners in one process: one watch per
// cluster and resource shared by every trigger on it, one cron for every
// schedule, and one executor for every action. A controller hands it the
// triggers each of its objects declares with Sync, and takes them away with
// Remove. kube-trigger's TriggerService controller is one such controller;
// KubeVela's Application controller is another.
package engine

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	rwtypes "github.com/kubevela/kube-trigger/pkg/source/builtin/k8sresourcewatcher/types"
)

// Owner is the object that declares a set of triggers.
type Owner struct {
	Kind      string
	Namespace string
	Name      string
	UID       types.UID
}

// String is the owner's key in the engine.
func (o Owner) String() string {
	return o.Kind + "/" + o.Namespace + "/" + o.Name
}

// Trigger is one source, filter and action.
type Trigger struct {
	// Name is unique within its owner.
	Name   string
	Source Source
	// Filter is a CUE expression, or a CEL one written $( ), over the event's
	// context. Empty lets every event through.
	Filter string
	Action Action
	// Debounce fires once for a burst of events on one object, with the last
	// of them, after the object has been quiet this long. Zero fires each.
	Debounce time.Duration
	// Cooldown drops an event that passes the filter less than this long after
	// the trigger last fired. Zero has none.
	Cooldown    time.Duration
	Concurrency Concurrency
	// Recorded is the trigger's status as its owner last wrote it, which the
	// engine starts from when it makes the trigger, so a restart keeps its
	// last firings and cooldown. It is not read again while the trigger runs.
	Recorded *TriggerStatus
}

// Source says what fires a trigger: a resource watch, a schedule, or events
// about the owner itself, exactly one.
type Source struct {
	Resource *ResourceSource
	Schedule *ScheduleSource
	Owner    *OwnerSource
	Poll     *PollSource
}

// PollSource fires when what a target reports changes, such as a new chart
// version in a Helm repository. Sources whose targets have one key share one
// poll, however many triggers use it.
type PollSource struct {
	// Kind names the source in the event's context, such as helm-repository.
	Kind   string
	Target PollTarget
	// Interval between polls; the shared poll runs as often as the most
	// frequent of its triggers asks. Zero is DefaultPollInterval.
	Interval time.Duration
}

// PollTarget is something to poll.
type PollTarget interface {
	// Key names what is polled; targets with one key are polled once for all.
	Key() string
	Poll(ctx context.Context) (PollResult, error)
}

// PollResult is what one poll found.
type PollResult struct {
	// State changes when what is polled changes; it is only compared.
	State string
	// Data is the event's context.data, and the trigger's Observed.
	Data map[string]interface{}
	// Allows says whether an owner may see the result; an owner refused is
	// shown the error as Waiting and never fires. Nil allows every owner.
	Allows func(Owner) error
}

// PollEvent is the event of a poll source.
type PollEvent struct {
	Type string `json:"type"`
	Key  string `json:"key"`
}

// OwnerSource fires on events the engine's caller emits about the owner, such
// as an Application's phase changing (Engine.Emit).
type OwnerSource struct {
	// Kind names the events, such as application.
	Kind string
	// Events to fire on; empty is every event of the kind.
	Events []string
}

// OwnerEvent is the event of an owner source.
type OwnerEvent struct {
	Type string `json:"type"`
}

// ResourceSource fires on changes to objects of one kind.
type ResourceSource struct {
	APIVersion string
	Kind       string
	// Namespace limits the watch to one namespace; empty is every namespace
	// the engine watches.
	Namespace      string
	Name           string
	MatchingLabels map[string]string
	// Events to fire on; empty is create, update and delete.
	Events   []rwtypes.EventType
	Clusters []string
}

// ScheduleSource fires on a cron schedule.
type ScheduleSource struct {
	Schedule string
	TimeZone string
}

// Concurrency says what happens to an event while the trigger's last action
// still runs.
type Concurrency string

const (
	// ConcurrencySerial runs them one after another, in order.
	ConcurrencySerial Concurrency = ""
	// ConcurrencyAllow runs them side by side.
	ConcurrencyAllow Concurrency = "Allow"
	// ConcurrencyForbid drops the event.
	ConcurrencyForbid Concurrency = "Forbid"
)

// Event is what an action is given.
type Event struct {
	Owner   Owner
	Trigger string
	// Context is what the filter saw: sourceType, event, data, timestamp, and
	// changed for an update.
	Context map[string]interface{}
}

// Action runs when a trigger fires. Run is called from the executor, so it
// may block until it is done or ctx ends.
type Action interface {
	Run(ctx context.Context, ev Event) error
}

// ActionFunc adapts a function to an Action.
type ActionFunc func(ctx context.Context, ev Event) error

// Run calls f.
func (f ActionFunc) Run(ctx context.Context, ev Event) error { return f(ctx, ev) }

// Result of a trigger's last action.
type Result string

const (
	// ResultSucceeded is an action that returned no error.
	ResultSucceeded Result = "Succeeded"
	// ResultFailed is an action that returned one.
	ResultFailed Result = "Failed"
	// ResultDropped is an event refused: by Forbid, or a full queue.
	ResultDropped Result = "Dropped"
)

// TriggerStatus is what the engine knows about one trigger.
type TriggerStatus struct {
	Name       string
	LastFired  *time.Time
	LastResult Result
	LastError  string
	NextFire   *time.Time
	// Observed is what a poll source last found, for an owner it allows.
	Observed map[string]interface{}
	// Waiting says why the trigger cannot fire yet, such as a kind that is not
	// installed; empty when it is watching.
	Waiting string
	// History is the trigger's last HistoryLength firings, newest first,
	// those dropped included.
	History []Firing
}

// HistoryLength is how many firings a trigger's History keeps.
const HistoryLength = 5

// Firing is one event that passed the filter and what came of it.
type Firing struct {
	// Time the event was handed to the action, or dropped.
	Time   time.Time
	Result Result
	Error  string
}

// ClusterClients returns the clients for a cluster. The engine lists and
// watches with a context carrying the cluster name (multicluster.WithCluster),
// so clients routed through cluster-gateway may be the same for every cluster.
type ClusterClients func(ctx context.Context, cluster string) (dynamic.Interface, meta.RESTMapper, error)

// Options configure an engine.
type Options struct {
	Clients ClusterClients
	// Namespace limits every watch to one namespace, for an install without
	// cluster-wide list rights. Empty watches every namespace.
	Namespace string
	// KeepSecretData keeps Secret values in the watch cache. Off, each value is
	// replaced by its hash, so filters can still see that data changed.
	KeepSecretData bool
	// DispatchWorkers run filters; default 4. One trigger's events are all
	// filtered by one of them, in the order they came.
	DispatchWorkers int
	// Workers, QueueSize, PerWorkerQPS and Timeout configure the executor
	// that runs actions; zero takes the defaults.
	Workers      int
	QueueSize    int
	PerWorkerQPS int
	Timeout      time.Duration
	// RetryFailed runs a failed action again, up to MaxRetries times (zero
	// runs it once), the first RetryDelay after it failed; off by default.
	RetryFailed bool
	MaxRetries  int
	RetryDelay  time.Duration
	// RetryInterval is how often a watch on a kind not yet installed is tried
	// again; default 30s.
	RetryInterval time.Duration
	// OnChange is called after a trigger's status changes, so a controller can
	// write it back. It must not block.
	OnChange func(Owner)
	// OnFiring is called once for each firing History records, with the
	// trigger's name, so a controller can report it as an event. It must not
	// block.
	OnFiring func(o Owner, trigger string, f Firing)
}

func (o *Options) defaults() {
	if o.DispatchWorkers <= 0 {
		o.DispatchWorkers = 4
	}
	if o.Workers <= 0 {
		o.Workers = 4
	}
	if o.QueueSize <= 0 {
		o.QueueSize = 1000
	}
	if o.PerWorkerQPS <= 0 {
		o.PerWorkerQPS = 10
	}
	if o.Timeout <= 0 {
		o.Timeout = 60 * time.Second
	}
	if o.RetryDelay <= 0 {
		o.RetryDelay = time.Second
	}
	if o.MaxRetries < 0 {
		o.MaxRetries = 0
	}
	if o.RetryInterval <= 0 {
		o.RetryInterval = 30 * time.Second
	}
}

func (s Source) validate() error {
	switch {
	case countSet(s.Resource != nil, s.Schedule != nil, s.Owner != nil, s.Poll != nil) > 1:
		return fmt.Errorf("a source is exactly one of a resource watch, a schedule, owner events or a poll")
	case s.Poll != nil:
		if s.Poll.Target == nil {
			return fmt.Errorf("a poll source needs a target")
		}
		if s.Poll.Kind == "" {
			return fmt.Errorf("a poll source needs a kind")
		}
	case s.Owner != nil:
		if s.Owner.Kind == "" {
			return fmt.Errorf("an owner source needs a kind")
		}
	case s.Resource != nil:
		if s.Resource.APIVersion == "" || s.Resource.Kind == "" {
			return fmt.Errorf("a resource source needs apiVersion and kind")
		}
		for _, ev := range s.Resource.Events {
			switch ev {
			case rwtypes.EventTypeCreate, rwtypes.EventTypeUpdate, rwtypes.EventTypeDelete:
			default:
				return fmt.Errorf("a resource source fires on create, update or delete, not %q", ev)
			}
		}
	case s.Schedule != nil:
		if s.Schedule.Schedule == "" {
			return fmt.Errorf("a schedule source needs a schedule")
		}
	default:
		return fmt.Errorf("a trigger needs a source")
	}
	return nil
}

func countSet(set ...bool) int {
	n := 0
	for _, b := range set {
		if b {
			n++
		}
	}
	return n
}
