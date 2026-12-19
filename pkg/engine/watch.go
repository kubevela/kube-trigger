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
	"slices"
	"sync"
	"time"

	"github.com/kubevela/pkg/multicluster"
	"github.com/sirupsen/logrus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"

	rwtypes "github.com/kubevela/kube-trigger/pkg/source/builtin/k8sresourcewatcher/types"
	"github.com/kubevela/kube-trigger/pkg/source/builtin/k8sresourcewatcher/utils"
)

const localCluster = "local"

// watchKey is what one shared informer watches.
type watchKey struct {
	cluster string
	gvr     schema.GroupVersionResource
}

// subscription is one trigger's interest in one cluster's objects of a kind.
type subscription struct {
	t       *trigger
	cluster string
	src     ResourceSource
	// selector is src.MatchingLabels, nil for none.
	selector labels.Selector
	events   map[rwtypes.EventType]bool
	// since is when the subscription was made: a create fires only for an
	// object made after it, so a new watch does not fire for what is there.
	since time.Time
	// key is set once the kind has resolved to a watch.
	key *watchKey
}

// sharedWatch is one informer and every subscription it serves, indexed by
// namespace ("" for those that want every namespace).
type sharedWatch struct {
	key      watchKey
	informer cache.SharedIndexInformer
	cancel   context.CancelFunc
	byNS     map[string]map[*subscription]struct{}
	count    int
}

// watchPool shares informers between subscriptions, starting one on the first
// subscription to a (cluster, resource) and stopping it after the last goes.
type watchPool struct {
	opts    *Options
	deliver func(s *subscription, typ rwtypes.EventType, obj metav1.Object, changed map[string]interface{})
	logger  *logrus.Entry

	mu      sync.Mutex
	ctx     context.Context
	watches map[watchKey]*sharedWatch
	// pending are subscriptions whose kind could not be resolved yet.
	pending map[*subscription]string
}

func newWatchPool(opts *Options, deliver func(*subscription, rwtypes.EventType, metav1.Object, map[string]interface{})) *watchPool {
	return &watchPool{
		opts:    opts,
		deliver: deliver,
		logger:  logrus.WithField("engine", "watch-pool"),
		watches: map[watchKey]*sharedWatch{},
		pending: map[*subscription]string{},
	}
}

// start runs every informer made before it, and retries pending subscriptions
// until ctx ends.
func (p *watchPool) start(ctx context.Context) {
	p.mu.Lock()
	p.ctx = ctx
	for _, w := range p.watches {
		p.run(w)
	}
	p.mu.Unlock()
	go func() {
		t := time.NewTicker(p.opts.RetryInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				p.retryPending()
			}
		}
	}()
}

// subscribe adds s; a kind that is not installed leaves it pending, retried
// until it is.
func (p *watchPool) subscribe(s *subscription) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.attach(s); err != nil {
		p.pending[s] = err.Error()
		p.logger.Warnf("cannot watch %s %s in cluster %s yet, trying again every %s: %s",
			s.src.APIVersion, s.src.Kind, s.cluster, p.opts.RetryInterval, err)
	}
}

func (p *watchPool) unsubscribe(s *subscription) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.pending, s)
	if s.key == nil {
		return
	}
	w := p.watches[*s.key]
	if w == nil {
		return
	}
	ns := w.byNS[s.src.Namespace]
	if _, ok := ns[s]; !ok {
		return
	}
	delete(ns, s)
	if len(ns) == 0 {
		delete(w.byNS, s.src.Namespace)
	}
	w.count--
	if w.count == 0 {
		if w.cancel != nil {
			w.cancel()
		}
		delete(p.watches, w.key)
		p.logger.Infof("stopped watching %s in cluster %s: no trigger wants it", w.key.gvr, w.key.cluster)
	}
}

// waiting returns why s is not watching yet, or "".
func (p *watchPool) waiting(s *subscription) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pending[s]
}

func (p *watchPool) retryPending() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for s := range p.pending {
		if err := p.attach(s); err == nil {
			delete(p.pending, s)
		} else {
			p.pending[s] = err.Error()
		}
	}
}

// attach resolves s's kind and adds it to the shared watch for it, making the
// watch if it is the first. Called with p.mu held.
func (p *watchPool) attach(s *subscription) error {
	gv, err := schema.ParseGroupVersion(s.src.APIVersion)
	if err != nil {
		return err
	}
	ctx := context.Background()
	if p.ctx != nil {
		ctx = p.ctx
	}
	_, mapper, err := p.opts.Clients(ctx, s.cluster)
	if err != nil {
		return err
	}
	mapping, err := mapper.RESTMapping(gv.WithKind(s.src.Kind).GroupKind(), gv.Version)
	if err != nil {
		return err
	}
	key := watchKey{cluster: s.cluster, gvr: mapping.Resource}
	w := p.watches[key]
	if w == nil {
		if w, err = p.newWatch(key); err != nil {
			return err
		}
		p.watches[key] = w
		if p.ctx != nil {
			p.run(w)
		}
	}
	ns := w.byNS[s.src.Namespace]
	if ns == nil {
		ns = map[*subscription]struct{}{}
		w.byNS[s.src.Namespace] = ns
	}
	ns[s] = struct{}{}
	w.count++
	s.key = &key
	return nil
}

func (p *watchPool) newWatch(key watchKey) (*sharedWatch, error) {
	ctx := context.Background()
	if p.ctx != nil {
		ctx = p.ctx
	}
	cli, _, err := p.opts.Clients(ctx, key.cluster)
	if err != nil {
		return nil, err
	}
	res := cli.Resource(key.gvr).Namespace(p.opts.Namespace)
	clusterCtx := func(ctx context.Context) context.Context { return multicluster.WithCluster(ctx, key.cluster) }
	// The wrapper tells the informer whether the client can stream the
	// initial list over a watch, so it falls back to a list when it cannot.
	lw := cache.ToListWatcherWithWatchListSemantics(&cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
			return res.List(clusterCtx(ctx), o)
		},
		WatchFuncWithContext: func(ctx context.Context, o metav1.ListOptions) (watch.Interface, error) {
			return res.Watch(clusterCtx(ctx), o)
		},
	}, cli)
	inf := cache.NewSharedIndexInformer(lw, &unstructured.Unstructured{}, 0, cache.Indexers{})
	if err := inf.SetTransform(cacheTransform(key.gvr, p.opts.KeepSecretData)); err != nil {
		return nil, err
	}
	w := &sharedWatch{key: key, informer: inf, byNS: map[string]map[*subscription]struct{}{}}
	if _, err := inf.AddEventHandler(p.handler(w)); err != nil {
		return nil, err
	}
	return w, nil
}

// run starts w's informer. Called with p.mu held and p.ctx set.
func (p *watchPool) run(w *sharedWatch) {
	ctx, cancel := context.WithCancel(p.ctx)
	w.cancel = cancel
	p.logger.Infof("watching %s in cluster %s", w.key.gvr, w.key.cluster)
	go w.informer.RunWithContext(ctx)
}

func (p *watchPool) handler(w *sharedWatch) cache.ResourceEventHandlerFuncs {
	return cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			p.dispatch(w, rwtypes.EventTypeCreate, obj, nil)
		},
		UpdateFunc: func(old, new interface{}) {
			oldMeta, oldOK := utils.GetObjectMetaData(old)
			newMeta, newOK := utils.GetObjectMetaData(new)
			if oldOK && newOK && oldMeta.GetResourceVersion() != "" && oldMeta.GetResourceVersion() == newMeta.GetResourceVersion() {
				return
			}
			changed, err := utils.MergePatch(old, new)
			if err != nil {
				p.logger.Errorf("cannot compute changed fields for an update of %s, handling it without: %s", w.key.gvr, err)
			}
			p.dispatch(w, rwtypes.EventTypeUpdate, new, changed)
		},
		DeleteFunc: func(obj interface{}) {
			p.dispatch(w, rwtypes.EventTypeDelete, obj, nil)
		},
	}
}

// dispatch hands an event to the subscriptions that want it: those on its
// namespace and those on every namespace, then by name, labels and event type.
func (p *watchPool) dispatch(w *sharedWatch, typ rwtypes.EventType, obj interface{}, changed map[string]interface{}) {
	m, ok := utils.GetObjectMetaData(obj)
	if !ok {
		return
	}
	p.mu.Lock()
	var matched []*subscription
	for _, ns := range []string{m.GetNamespace(), ""} {
		for s := range w.byNS[ns] {
			if s.matches(typ, m) {
				matched = append(matched, s)
			}
		}
		if m.GetNamespace() == "" {
			break
		}
	}
	p.mu.Unlock()
	for _, s := range matched {
		p.deliver(s, typ, m, changed)
	}
}

func (s *subscription) matches(typ rwtypes.EventType, m metav1.Object) bool {
	if !s.events[typ] {
		return false
	}
	if s.src.Name != "" && s.src.Name != m.GetName() {
		return false
	}
	if s.selector != nil && !s.selector.Matches(labels.Set(m.GetLabels())) {
		return false
	}
	if typ == rwtypes.EventTypeCreate && !m.GetCreationTimestamp().After(s.since) {
		return false
	}
	return true
}

func newSubscriptions(t *trigger, src ResourceSource, now time.Time) []*subscription {
	events := map[rwtypes.EventType]bool{}
	listen := src.Events
	if len(listen) == 0 {
		listen = []rwtypes.EventType{rwtypes.EventTypeCreate, rwtypes.EventTypeUpdate, rwtypes.EventTypeDelete}
	}
	for _, e := range listen {
		events[e] = true
	}
	var selector labels.Selector
	if len(src.MatchingLabels) > 0 {
		selector = labels.SelectorFromSet(src.MatchingLabels)
	}
	clusters := slices.Clone(src.Clusters)
	if len(clusters) == 0 {
		clusters = []string{localCluster}
	}
	slices.Sort(clusters)
	clusters = slices.Compact(clusters)
	subs := make([]*subscription, 0, len(clusters))
	for _, c := range clusters {
		subs = append(subs, &subscription{t: t, cluster: c, src: src, selector: selector, events: events, since: now})
	}
	return subs
}

// stats reports the pool's shared watches, for tests and metrics.
func (p *watchPool) stats() map[string]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]int{}
	for k, w := range p.watches {
		out[fmt.Sprintf("%s/%s", k.cluster, k.gvr.String())] = w.count
	}
	return out
}
