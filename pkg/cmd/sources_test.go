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

package cmd

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/kubevela/kube-trigger/api/v1alpha1"
	"github.com/kubevela/kube-trigger/pkg/eventhandler"
	sourceregistry "github.com/kubevela/kube-trigger/pkg/source/registry"
	"github.com/kubevela/kube-trigger/pkg/source/types"
)

func trigger(sourceType, properties string) v1alpha1.TriggerMeta {
	return v1alpha1.TriggerMeta{Source: v1alpha1.Source{
		Type:       sourceType,
		Properties: &runtime.RawExtension{Raw: []byte(properties)},
	}}
}

func noopHandler(v1alpha1.TriggerMeta) (eventhandler.EventHandler, error) {
	return eventhandler.New(), nil
}

func TestEveryCronTriggerGetsASourceToRun(t *testing.T) {
	sources, err := initSources([]v1alpha1.TriggerMeta{
		trigger("cronjob", `{"schedule":"0 1 * * *"}`),
		trigger("cronjob", `{"schedule":"0 2 * * *"}`),
		trigger("cronjob", `{"schedule":"0 3 * * *"}`),
	}, sourceregistry.NewWithBuiltinSources(), noopHandler)
	require.NoError(t, err)
	assert.Len(t, sources, 3)
}

func TestTriggersOfASingletonSourceShareOne(t *testing.T) {
	sources, err := initSources([]v1alpha1.TriggerMeta{
		trigger("resource-watcher", `{"apiVersion":"v1","kind":"ConfigMap"}`),
		trigger("resource-watcher", `{"apiVersion":"apps/v1","kind":"Deployment"}`),
	}, sourceregistry.NewWithBuiltinSources(), noopHandler)
	require.NoError(t, err)
	assert.Len(t, sources, 1)
}

func TestATriggerThatCannotBeSetUpIsSkipped(t *testing.T) {
	testcases := map[string]v1alpha1.TriggerMeta{
		"its source type does not exist":   trigger("no-such-source", `{}`),
		"its source cannot be initialized": trigger("cronjob", `{"schedule":"not a schedule"}`),
	}

	for name, broken := range testcases {
		t.Run(name, func(t *testing.T) {
			sources, err := initSources([]v1alpha1.TriggerMeta{
				broken,
				trigger("cronjob", `{"schedule":"0 1 * * *"}`),
			}, sourceregistry.NewWithBuiltinSources(), noopHandler)
			require.NoError(t, err)
			assert.Len(t, sources, 1, "the trigger after the broken one still runs")
		})
	}
}

func TestATriggerWhoseHandlerCannotBeBuiltIsAnError(t *testing.T) {
	failing := func(v1alpha1.TriggerMeta) (eventhandler.EventHandler, error) {
		return nil, errors.New("filter does not compile")
	}

	_, err := initSources([]v1alpha1.TriggerMeta{
		trigger("cronjob", `{"schedule":"0 1 * * *"}`),
	}, sourceregistry.NewWithBuiltinSources(), failing)

	assert.ErrorContains(t, err, "filter does not compile")
}

// recordingSource records whether it was asked to start and whether it did,
// and fails to if told to.
type recordingSource struct {
	fail    bool
	called  bool
	started bool
}

func (s *recordingSource) New() types.Source { return &recordingSource{} }
func (s *recordingSource) Init(*runtime.RawExtension, eventhandler.EventHandler) error {
	return nil
}
func (s *recordingSource) Type() string    { return "recording" }
func (s *recordingSource) Singleton() bool { return false }
func (s *recordingSource) Run(context.Context) error {
	s.called = true
	if s.fail {
		return errors.New("cannot start")
	}
	s.started = true
	return nil
}

func TestASourceThatFailsToStartDoesNotStopTheOthers(t *testing.T) {
	first, broken, last := &recordingSource{}, &recordingSource{fail: true}, &recordingSource{}

	runSources(context.Background(), []types.Source{first, broken, last})

	assert.True(t, first.started)
	assert.True(t, broken.called, "the failing source was asked to start")
	assert.False(t, broken.started)
	assert.True(t, last.started)
}
