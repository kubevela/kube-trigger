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
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

// DefaultPollInterval is how often a poll source polls when it sets no interval.
const DefaultPollInterval = 5 * time.Minute

// sharedPoll is one target polled for every trigger whose source has its key.
type sharedPoll struct {
	key    string
	target PollTarget
	subs   map[*pollSub]bool
	cancel context.CancelFunc
	// wake cuts the wait short when a subscriber asks to poll more often.
	wake chan struct{}
	wait time.Duration

	known  bool
	state  string
	data   map[string]interface{}
	allows func(Owner) error
}

// pollSub is one trigger's use of a shared poll. Guarded by the pool's mu.
type pollSub struct {
	t        *trigger
	key      string
	kind     string
	interval time.Duration
	target   PollTarget

	seeded   bool
	baseline string
	data     map[string]interface{}
	waiting  string
	// recorded is what the trigger's status last recorded, which the first
	// poll is compared with in place of a baseline.
	recorded map[string]interface{}
}

type pollPool struct {
	logger  *logrus.Entry
	deliver func(s *pollSub, previous, data map[string]interface{})
	// notify reports a change to an owner's status that fired nothing.
	notify func(Owner)

	mu    sync.Mutex
	ctx   context.Context
	polls map[string]*sharedPoll
}

func newPollPool(logger *logrus.Entry, deliver func(*pollSub, map[string]interface{}, map[string]interface{}), notify func(Owner)) *pollPool {
	return &pollPool{logger: logger, deliver: deliver, notify: notify, polls: map[string]*sharedPoll{}}
}

func newPollSub(t *trigger, s PollSource, recorded map[string]interface{}) *pollSub {
	interval := s.Interval
	if interval <= 0 {
		interval = DefaultPollInterval
	}
	return &pollSub{t: t, key: s.Target.Key(), kind: s.Kind, interval: interval, target: s.Target, recorded: recorded}
}

func (p *pollPool) start(ctx context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ctx = ctx
	for _, sp := range p.polls {
		p.run(sp)
	}
}

// subscribe adds s to the poll of its key, starting one if none runs. A poll
// that has already reported gives s its state at once, which fires only when
// it differs from what s's trigger recorded; the caller delivers that.
func (p *pollPool) subscribe(s *pollSub) (previous, data map[string]interface{}, fire bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	sp, ok := p.polls[s.key]
	if !ok {
		sp = &sharedPoll{key: s.key, target: s.target, subs: map[*pollSub]bool{}, wake: make(chan struct{}, 1)}
		p.polls[s.key] = sp
		if p.ctx != nil {
			p.run(sp)
		}
	}
	sp.subs[s] = true
	if sp.wait > 0 && s.interval < sp.wait {
		select {
		case sp.wake <- struct{}{}:
		default:
		}
	}
	if !sp.known {
		return nil, nil, false
	}
	previous, fire = p.apply(sp, s)
	return previous, sp.data, fire
}

func (p *pollPool) unsubscribe(s *pollSub) {
	p.mu.Lock()
	defer p.mu.Unlock()
	sp, ok := p.polls[s.key]
	if !ok {
		return
	}
	delete(sp.subs, s)
	if len(sp.subs) == 0 {
		if sp.cancel != nil {
			sp.cancel()
		}
		delete(p.polls, s.key)
		p.logger.Infof("stopped polling %s: no trigger wants it", s.key)
	}
}

// run polls sp until it is cancelled, as often as its most frequent
// subscriber asks. Called with p.mu held and p.ctx set.
func (p *pollPool) run(sp *sharedPoll) {
	ctx, cancel := context.WithCancel(p.ctx)
	sp.cancel = cancel
	p.logger.Infof("polling %s", sp.key)
	go func() {
		for {
			res, err := sp.target.Poll(ctx)
			if ctx.Err() != nil {
				return
			}
			polled := time.Now()
			if !p.sleep(ctx, sp, polled, p.observe(sp, res, err)) {
				return
			}
		}
	}()
}

// sleep waits until the next poll is due, which a subscriber asking for a
// shorter interval brings forward, reporting false once ctx ends.
func (p *pollPool) sleep(ctx context.Context, sp *sharedPoll, polled time.Time, wait time.Duration) bool {
	for {
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
			return true
		case <-sp.wake:
			timer.Stop()
			if wait = p.interval(sp) - time.Since(polled); wait <= 0 {
				return true
			}
		}
	}
}

// observe records a poll's result on every subscriber and delivers the
// changes, returning how long to wait before the next poll.
func (p *pollPool) observe(sp *sharedPoll, res PollResult, err error) time.Duration {
	type change struct {
		s              *pollSub
		previous, data map[string]interface{}
	}
	var changes []change
	quiet := map[Owner]bool{}
	p.mu.Lock()
	if err != nil {
		p.logger.Warnf("poll of %s failed: %s", sp.key, err)
		for s := range sp.subs {
			waiting := "the last poll failed: " + err.Error()
			if s.waiting != waiting {
				s.waiting = waiting
				quiet[s.t.owner] = true
			}
		}
	} else {
		sp.known, sp.state, sp.data, sp.allows = true, res.State, res.Data, res.Allows
		for s := range sp.subs {
			waiting, seeded, baseline := s.waiting, s.seeded, s.baseline
			if previous, fire := p.apply(sp, s); fire {
				changes = append(changes, change{s, previous, res.Data})
			} else if s.waiting != waiting || s.seeded != seeded || s.baseline != baseline {
				quiet[s.t.owner] = true
			}
		}
	}
	sp.wait = p.minInterval(sp)
	p.mu.Unlock()
	for _, c := range changes {
		p.deliver(c.s, c.previous, c.data)
	}
	for o := range quiet {
		p.notify(o)
	}
	return sp.wait
}

func (p *pollPool) interval(sp *sharedPoll) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.minInterval(sp)
}

// minInterval is the shortest interval sp's subscribers ask for. Called with
// p.mu held.
func (p *pollPool) minInterval(sp *sharedPoll) time.Duration {
	wait := time.Duration(0)
	for s := range sp.subs {
		if wait == 0 || s.interval < wait {
			wait = s.interval
		}
	}
	if wait == 0 {
		wait = DefaultPollInterval
	}
	return wait
}

// apply gives s the poll's state: the first it sees is its baseline, unless it
// differs from what the trigger's status recorded, and a later one that
// differs fires with the data it replaces. Called with p.mu held.
func (p *pollPool) apply(sp *sharedPoll, s *pollSub) (previous map[string]interface{}, fire bool) {
	if sp.allows != nil {
		if err := sp.allows(s.t.owner); err != nil {
			s.waiting, s.seeded, s.data = err.Error(), false, nil
			s.t.setObserved(nil)
			return nil, false
		}
	}
	s.waiting = ""
	s.t.setObserved(sp.data)
	if !s.seeded {
		recorded := s.recorded
		s.seeded, s.baseline, s.data, s.recorded = true, sp.state, sp.data, nil
		if recorded != nil && !sameFound(recorded, sp.data) {
			return recorded, true
		}
		return nil, false
	}
	if s.baseline == sp.state {
		return nil, false
	}
	previous = s.data
	s.baseline, s.data = sp.state, sp.data
	return previous, true
}

// sameFound compares what two polls found as status records it, as strings.
func sameFound(a, b map[string]interface{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		w, ok := b[k]
		if !ok || fmt.Sprint(v) != fmt.Sprint(w) {
			return false
		}
	}
	return true
}

func (p *pollPool) waiting(s *pollSub) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return s.waiting
}

func (p *pollPool) stats() map[string]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]int, len(p.polls))
	for k, sp := range p.polls {
		out[k] = len(sp.subs)
	}
	return out
}
