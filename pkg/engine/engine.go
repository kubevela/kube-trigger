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
	"hash/fnv"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/sirupsen/logrus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"

	"github.com/kubevela/kube-trigger/pkg/executor"
	"github.com/kubevela/kube-trigger/pkg/expression"
	"github.com/kubevela/kube-trigger/pkg/filter"
	rwtypes "github.com/kubevela/kube-trigger/pkg/source/builtin/k8sresourcewatcher/types"
)

// Source types, as a TriggerService or an Application names them.
const (
	SourceTypeResourceWatcher = "resource-watcher"
	SourceTypeCron            = "cronjob"
)

// Engine runs the triggers of every owner handed to it.
type Engine struct {
	opts   Options
	logger *logrus.Entry
	pool   *watchPool
	polls  *pollPool
	cron   *cron.Cron
	exe    *executor.Executor
	// queues hold firings to filter, one per dispatch worker; a trigger's
	// firings all go to one, so they are filtered in the order they came.
	queues []workqueue.TypedInterface[*firing]

	mu     sync.Mutex
	owners map[string]map[string]*trigger
}

// trigger is a Trigger as the engine runs it.
type trigger struct {
	owner Owner
	name  string

	// mu guards what Sync may swap in place and what firing records.
	mu      sync.Mutex
	spec    Trigger
	filter  *compiledFilter
	running int
	status  TriggerStatus
	// stopped is set once the trigger is removed or replaced, so firings
	// already queued for it are dropped.
	stopped  bool
	debounce map[string]*time.Timer

	subs  []*subscription
	poll  *pollSub
	entry cron.EntryID
	// onFiring is the engine's Options.OnFiring.
	onFiring func(Owner, string, Firing)
}

// recorded is the status a new trigger starts from: what its owner last
// wrote of its firings and what it found, but not its next run or what it
// waits on, which the engine works out again.
func recorded(spec Trigger) TriggerStatus {
	st := TriggerStatus{Name: spec.Name}
	if r := spec.Recorded; r != nil {
		st.LastFired, st.LastResult, st.LastError = r.LastFired, r.LastResult, r.LastError
		st.Observed = maps.Clone(r.Observed)
		st.History = slices.Clone(r.History)
		if len(st.History) > HistoryLength {
			st.History = st.History[:HistoryLength]
		}
	}
	return st
}

func (t *trigger) setObserved(data map[string]interface{}) {
	t.mu.Lock()
	t.status.Observed = data
	t.mu.Unlock()
}

type firing struct {
	t   *trigger
	ctx map[string]interface{}
}

// New makes an engine; it watches nothing until Start.
func New(opts Options) (*Engine, error) {
	if opts.Clients == nil {
		return nil, fmt.Errorf("engine needs Clients")
	}
	opts.defaults()
	exe, err := executor.New(executor.Config{
		QueueSize:            opts.QueueSize,
		Workers:              opts.Workers,
		PerWorkerQPS:         opts.PerWorkerQPS,
		Timeout:              opts.Timeout,
		BaseRetryDelay:       opts.RetryDelay,
		MaxJobRetries:        opts.MaxRetries,
		RetryJobAfterFailure: opts.RetryFailed,
	})
	if err != nil {
		return nil, err
	}
	e := &Engine{
		opts:   opts,
		logger: logrus.WithField("engine", "trigger"),
		cron:   cron.New(),
		exe:    exe,
		owners: map[string]map[string]*trigger{},
	}
	for i := 0; i < opts.DispatchWorkers; i++ {
		e.queues = append(e.queues, workqueue.NewTyped[*firing]())
	}
	e.pool = newWatchPool(&e.opts, e.fromWatch)
	e.polls = newPollPool(logrus.WithField("engine", "poll-pool"), e.fromPoll, e.changed)
	return e, nil
}

// Start runs the engine until ctx ends. It is a controller-runtime Runnable.
func (e *Engine) Start(ctx context.Context) error {
	e.pool.start(ctx)
	e.polls.start(ctx)
	e.cron.Start()
	for _, q := range e.queues {
		go func() {
			for e.dispatchNext(ctx, q) {
			}
		}()
	}
	go func() {
		<-ctx.Done()
		for _, q := range e.queues {
			q.ShutDown()
		}
	}()
	e.exe.RunJobs(ctx)
	<-e.cron.Stop().Done()
	return nil
}

// NeedLeaderElection runs the engine on the leader only.
func (e *Engine) NeedLeaderElection() bool { return true }

// Sync makes o's triggers the ones given. A trigger whose source is unchanged
// keeps its watch or schedule, and takes the new filter and action in place.
// Sync and Remove for one owner must not run at once, as a controller's
// reconciles of one object never do.
func (e *Engine) Sync(o Owner, triggers []Trigger) error {
	compiled := make(map[string]*compiledFilter, len(triggers))
	for _, t := range triggers {
		if _, dup := compiled[t.Name]; dup {
			return fmt.Errorf("trigger %s is named twice", t.Name)
		}
		f, err := e.validate(t)
		if err != nil {
			return err
		}
		compiled[t.Name] = f
	}
	var schedules []*trigger

	e.mu.Lock()
	have := e.owners[o.String()]
	if have == nil {
		have = map[string]*trigger{}
	}
	next := make(map[string]*trigger, len(triggers))
	now := time.Now()
	var add, drop []*trigger
	for _, spec := range triggers {
		t := have[spec.Name]
		if t != nil && reflect.DeepEqual(t.spec.Source, spec.Source) {
			t.mu.Lock()
			t.spec = spec
			t.filter = compiled[spec.Name]
			t.mu.Unlock()
			next[spec.Name] = t
			continue
		}
		if t != nil {
			drop = append(drop, t)
		}
		nt := &trigger{owner: o, name: spec.Name, spec: spec, filter: compiled[spec.Name], onFiring: e.opts.OnFiring,
			status: recorded(spec), debounce: map[string]*time.Timer{}}
		switch {
		case spec.Source.Resource != nil:
			nt.subs = newSubscriptions(nt, *spec.Source.Resource, now)
		case spec.Source.Schedule != nil:
			schedules = append(schedules, nt)
		case spec.Source.Poll != nil:
			// A trigger the engine already ran under another source has a record
			// of that source, not of this one.
			var found map[string]interface{}
			if t == nil {
				found = nt.status.Observed
			}
			nt.poll = newPollSub(nt, *spec.Source.Poll, found)
		}
		next[spec.Name] = nt
		add = append(add, nt)
	}
	for name, t := range have {
		if _, ok := next[name]; !ok {
			drop = append(drop, t)
		}
	}
	if len(next) == 0 {
		delete(e.owners, o.String())
	} else {
		e.owners[o.String()] = next
	}
	e.mu.Unlock()

	for _, t := range drop {
		e.stop(t)
	}
	for _, t := range add {
		for _, s := range t.subs {
			e.pool.subscribe(s)
		}
		if t.poll != nil {
			if previous, data, fire := e.polls.subscribe(t.poll); fire {
				e.fromPoll(t.poll, previous, data)
			}
		}
	}
	for _, t := range schedules {
		id, _ := e.cron.AddFunc(scheduleSpec(*t.spec.Source.Schedule), e.fromSchedule(t, *t.spec.Source.Schedule))
		t.mu.Lock()
		t.entry = id
		t.mu.Unlock()
	}
	return nil
}

// Validate reports whether Sync would take t, so a caller can set aside one
// bad trigger and sync the rest.
func (e *Engine) Validate(t Trigger) error {
	_, err := e.validate(t)
	return err
}

func (e *Engine) validate(t Trigger) (*compiledFilter, error) {
	f, err := check(t)
	if err != nil {
		return nil, err
	}
	if r := t.Source.Resource; r != nil && e.opts.Namespace != "" && r.Namespace != e.opts.Namespace {
		return nil, fmt.Errorf("trigger %s: this engine watches namespace %s only", t.Name, e.opts.Namespace)
	}
	return f, nil
}

// Check reports whether t is well formed, whatever engine runs it: what an
// admission webhook can check before a controller syncs it.
func Check(t Trigger) error {
	_, err := check(t)
	return err
}

func check(t Trigger) (*compiledFilter, error) {
	if t.Name == "" {
		return nil, fmt.Errorf("a trigger needs a name")
	}
	if err := t.Source.validate(); err != nil {
		return nil, fmt.Errorf("trigger %s: %w", t.Name, err)
	}
	if s := t.Source.Schedule; s != nil {
		if _, err := cron.ParseStandard(scheduleSpec(*s)); err != nil {
			return nil, fmt.Errorf("trigger %s: schedule: %w", t.Name, err)
		}
	}
	if t.Action == nil {
		return nil, fmt.Errorf("trigger %s needs an action", t.Name)
	}
	switch t.Concurrency {
	case ConcurrencySerial, ConcurrencyAllow, ConcurrencyForbid:
	default:
		return nil, fmt.Errorf("trigger %s: concurrency is Allow, Forbid or unset, not %q", t.Name, t.Concurrency)
	}
	if t.Debounce < 0 || t.Cooldown < 0 {
		return nil, fmt.Errorf("trigger %s: debounce and cooldown cannot be negative", t.Name)
	}
	f, err := compileFilter(t.Filter)
	if err != nil {
		return nil, fmt.Errorf("trigger %s: filter: %w", t.Name, err)
	}
	return f, nil
}

// Remove drops every trigger o has.
func (e *Engine) Remove(o Owner) {
	e.mu.Lock()
	have := e.owners[o.String()]
	delete(e.owners, o.String())
	e.mu.Unlock()
	for _, t := range have {
		e.stop(t)
	}
}

// Status returns o's triggers as the engine sees them, in no set order.
func (e *Engine) Status(o Owner) []TriggerStatus {
	e.mu.Lock()
	have := e.owners[o.String()]
	ts := make([]*trigger, 0, len(have))
	for _, t := range have {
		ts = append(ts, t)
	}
	e.mu.Unlock()
	out := make([]TriggerStatus, 0, len(ts))
	for _, t := range ts {
		t.mu.Lock()
		st, entry := t.status, t.entry
		st.History = slices.Clone(st.History)
		st.Observed = maps.Clone(st.Observed)
		t.mu.Unlock()
		if entry != 0 {
			if next := e.cron.Entry(entry).Next; !next.IsZero() {
				st.NextFire = &next
			}
		}
		for _, s := range t.subs {
			if w := e.pool.waiting(s); w != "" {
				st.Waiting = w
			}
		}
		if t.poll != nil {
			st.Waiting = e.polls.waiting(t.poll)
		}
		out = append(out, st)
	}
	return out
}

// Polls reports each shared poll by key and how many triggers it serves.
func (e *Engine) Polls() map[string]int { return e.polls.stats() }

func (e *Engine) fromPoll(s *pollSub, previous, data map[string]interface{}) {
	e.enqueue(&firing{t: s.t, ctx: pollContext(s.kind, s.key, previous, data)})
	e.changed(s.t.owner)
}

// Watches reports each shared watch and how many subscriptions it serves.
func (e *Engine) Watches() map[string]int { return e.pool.stats() }

func (e *Engine) stop(t *trigger) {
	for _, s := range t.subs {
		e.pool.unsubscribe(s)
	}
	if t.poll != nil {
		e.polls.unsubscribe(t.poll)
	}
	t.mu.Lock()
	t.stopped = true
	if t.entry != 0 {
		e.cron.Remove(t.entry)
	}
	for k, timer := range t.debounce {
		timer.Stop()
		delete(t.debounce, k)
	}
	t.mu.Unlock()
}

func (e *Engine) fromWatch(s *subscription, typ rwtypes.EventType, obj metav1.Object, changed map[string]interface{}) {
	c := watchContext(typ, s.cluster, obj, changed)
	t := s.t
	t.mu.Lock()
	window := t.spec.Debounce
	if window <= 0 {
		t.mu.Unlock()
		e.enqueue(&firing{t: t, ctx: c})
		return
	}
	key := s.cluster + "/" + obj.GetNamespace() + "/" + obj.GetName()
	if timer, ok := t.debounce[key]; ok {
		timer.Stop()
	}
	t.debounce[key] = time.AfterFunc(window, func() {
		t.mu.Lock()
		delete(t.debounce, key)
		t.mu.Unlock()
		e.enqueue(&firing{t: t, ctx: c})
	})
	t.mu.Unlock()
}

// Emit hands o's triggers with an owner source of this kind an event, such as
// an Application's phase changing; data is the event's context.data.
func (e *Engine) Emit(o Owner, kind, event string, data interface{}) {
	e.mu.Lock()
	var fire []*trigger
	for _, t := range e.owners[o.String()] {
		src := t.spec.Source.Owner
		if src == nil || src.Kind != kind {
			continue
		}
		if src.fires(event) {
			fire = append(fire, t)
		}
	}
	e.mu.Unlock()
	for _, t := range fire {
		e.enqueue(&firing{t: t, ctx: ownerContext(kind, event, data)})
	}
}

// CronEvent is the event a schedule fires with.
type CronEvent struct {
	Schedule  string      `json:"schedule"`
	TimeZone  string      `json:"timeZone,omitempty"`
	TimeFired metav1.Time `json:"timeFired"`
}

func (e *Engine) fromSchedule(t *trigger, s ScheduleSource) func() {
	return func() {
		ev := CronEvent{Schedule: s.Schedule, TimeZone: s.TimeZone, TimeFired: metav1.Now()}
		e.enqueue(&firing{t: t, ctx: cronContext(ev)})
	}
}

// enqueue queues f on its trigger's queue.
func (e *Engine) enqueue(f *firing) {
	h := fnv.New32a()
	_, _ = h.Write([]byte(f.t.owner.String() + "/" + f.t.name))
	e.queues[h.Sum32()%uint32(len(e.queues))].Add(f)
}

func (e *Engine) dispatchNext(ctx context.Context, q workqueue.TypedInterface[*firing]) bool {
	f, quit := q.Get()
	if quit {
		return false
	}
	defer q.Done(f)
	e.fire(ctx, f.t, f.ctx)
	return true
}

// fire runs t's filter over an event and, if it passes, hands the action to
// the executor.
func (e *Engine) fire(ctx context.Context, t *trigger, c map[string]interface{}) {
	t.mu.Lock()
	spec, f, stopped := t.spec, t.filter, t.stopped
	t.mu.Unlock()
	if stopped {
		return
	}
	kept, err := f.match(ctx, c)
	if err != nil {
		e.logger.Errorf("trigger %s of %s: filter: %s", t.name, t.owner, err)
	}
	if !kept {
		return
	}
	now := time.Now()
	t.mu.Lock()
	if t.stopped {
		t.mu.Unlock()
		return
	}
	if spec.Concurrency == ConcurrencyForbid && t.running > 0 {
		t.status.LastResult = ResultDropped
		t.status.LastError = "the last firing was still running"
		t.record(Firing{Time: now, Result: ResultDropped, Error: t.status.LastError})
		t.mu.Unlock()
		e.changed(t.owner)
		return
	}
	if last := t.status.LastFired; spec.Cooldown > 0 && last != nil && now.Before(last.Add(spec.Cooldown)) {
		t.status.LastResult = ResultDropped
		t.status.LastError = "cooling down until " + last.Add(spec.Cooldown).UTC().Format(time.RFC3339)
		t.record(Firing{Time: now, Result: ResultDropped, Error: t.status.LastError})
		t.mu.Unlock()
		e.changed(t.owner)
		return
	}
	t.running++
	t.status.LastFired = &now
	t.mu.Unlock()
	err = e.exe.AddJob(&job{e: e, t: t, action: spec.Action, concurrency: spec.Concurrency, fired: now,
		ev: Event{Owner: t.owner, Trigger: t.name, Context: c}})
	if err != nil {
		e.finish(t, now, ResultDropped, err)
		return
	}
	// The owner records the firing before the action ends, so a restart in
	// between keeps its cooldown.
	e.changed(t.owner)
}

func (e *Engine) finish(t *trigger, fired time.Time, r Result, err error) {
	t.mu.Lock()
	t.running--
	t.status.LastResult = r
	t.status.LastError = ""
	if err != nil {
		t.status.LastError = err.Error()
	}
	t.record(Firing{Time: fired, Result: r, Error: t.status.LastError})
	t.mu.Unlock()
	e.changed(t.owner)
}

// record puts f first in t's history, keeping HistoryLength, and reports it
// to OnFiring. Called with t.mu held.
func (t *trigger) record(f Firing) {
	if t.onFiring != nil {
		t.onFiring(t.owner, t.name, f)
	}
	h := append([]Firing{f}, t.status.History...)
	if len(h) > HistoryLength {
		h = h[:HistoryLength]
	}
	t.status.History = h
}

func (e *Engine) changed(o Owner) {
	if e.opts.OnChange != nil {
		e.opts.OnChange(o)
	}
}

// job runs one firing's action in the executor. Jobs of one trigger share an
// ID, so the executor runs them one at a time unless the trigger allows more.
type job struct {
	e           *Engine
	t           *trigger
	action      Action
	concurrency Concurrency
	ev          Event
	// fired is when the event was handed to the action.
	fired time.Time
	// attempts counts the executor's runs of this job, retries included.
	attempts int
}

func (j *job) Type() string { return "trigger" }
func (j *job) ID() string   { return j.t.owner.String() + "/" + j.t.name }
func (j *job) Run(ctx context.Context) error {
	err := j.action.Run(ctx, j.ev)
	if err == nil {
		// The executor fails a job that ran past its deadline.
		err = ctx.Err()
	}
	j.attempts++
	// The executor runs a failed job again while it has retries left, so a
	// firing has one result: its last run's.
	if err != nil && j.e.opts.RetryFailed && j.attempts <= j.e.opts.MaxRetries {
		return err
	}
	r := ResultSucceeded
	if err != nil {
		r = ResultFailed
	}
	j.e.finish(j.t, j.fired, r, err)
	return err
}
func (j *job) AllowConcurrency() bool { return j.concurrency == ConcurrencyAllow }

// compiledFilter is a trigger's filter, parsed once at Sync.
type compiledFilter struct {
	cel *expression.Filter
	cue string
}

func compileFilter(expr string) (*compiledFilter, error) {
	if expr == "" {
		return &compiledFilter{}, nil
	}
	cel, isCEL, err := expression.NewFilter(expr)
	if err != nil {
		return nil, err
	}
	if isCEL {
		return &compiledFilter{cel: cel}, nil
	}
	if _, err := filter.BuildFilterTemplate(expr); err != nil {
		return nil, err
	}
	return &compiledFilter{cue: expr}, nil
}

func (f *compiledFilter) match(ctx context.Context, c map[string]interface{}) (bool, error) {
	switch {
	case f.cel != nil:
		return f.cel.Eval(ctx, c)
	case f.cue != "":
		return filter.ApplyFilter(ctx, c, f.cue)
	default:
		return true, nil
	}
}

// scheduleSpec is the schedule as cron reads it. A schedule written with its
// own TZ= or CRON_TZ= keeps it, and TimeZone is ignored, as the cronjob source
// does.
func scheduleSpec(s ScheduleSource) string {
	if strings.HasPrefix(s.Schedule, "TZ=") || strings.HasPrefix(s.Schedule, "CRON_TZ=") {
		return s.Schedule
	}
	if s.TimeZone != "" {
		return "TZ=" + s.TimeZone + " " + s.Schedule
	}
	return s.Schedule
}
