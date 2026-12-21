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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/kubevela/kube-trigger/api/core/v1alpha1"
	"github.com/kubevela/kube-trigger/api/v1alpha1"
	"github.com/kubevela/kube-trigger/pkg/engine"
)

func noClients(context.Context, string) (dynamic.Interface, meta.RESTMapper, error) {
	return nil, nil, nil
}

// The config file's triggers run in the engine, each named as written or by
// its place, and one that cannot start leaves the rest running.
func TestTheConfigFileRunsInTheEngine(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1alpha1.TriggerDefinition{
		ObjectMeta: metav1.ObjectMeta{Namespace: "vela-system", Name: "record"},
		Spec: corev1alpha1.TriggerDefinitionSpec{Type: corev1alpha1.TypeAction, Templates: map[string]string{
			"main.cue": "parameter: {message: *\"\" | string}",
		}},
	}).Build()
	e, err := engine.New(engine.Options{Clients: noClients})
	require.NoError(t, err)

	withAction := func(tm v1alpha1.TriggerMeta, typ string) v1alpha1.TriggerMeta {
		tm.Action = v1alpha1.ActionMeta{Type: typ}
		return tm
	}
	named := withAction(trigger("cronjob", `{"schedule":"@every 1h"}`), "record")
	named.Name = "hourly"
	got := engineTriggers(context.Background(), e, cli, []v1alpha1.TriggerMeta{
		named,
		withAction(trigger("cronjob", `{"schedule":"@every 2h"}`), "record"),
		withAction(trigger("cronjob", `{"schedule":"@every 3h"}`), "no-such-action"),
		withAction(trigger("no-such-source", `{}`), "record"),
		suspended(withAction(trigger("cronjob", `{"schedule":"@every 4h"}`), "record")),
	})
	names := make([]string, 0, len(got))
	for _, tr := range got {
		names = append(names, tr.Name)
	}
	require.Equal(t, []string{"hourly", "trigger-1"}, names)
	require.NoError(t, e.Sync(configOwner, got))
}

func TestEngineOptionsKeepTheFlags(t *testing.T) {
	o := &option{Workers: 3, QueueSize: 7, PerWorkerQPS: 2, Timeout: 9, ActionRetry: true, MaxRetry: 4, RetryDelay: 5,
		KeepSecretData: true}
	got := o.engineOptions(noClients)
	require.True(t, got.KeepSecretData)
	require.Equal(t, 3, got.Workers)
	require.Equal(t, 7, got.QueueSize)
	require.Equal(t, 2, got.PerWorkerQPS)
	require.Equal(t, 9*time.Second, got.Timeout)
	require.True(t, got.RetryFailed)
	require.Equal(t, 4, got.MaxRetries)
	require.Equal(t, 5*time.Second, got.RetryDelay)
}

func TestAZeroRetryDelayIsRefused(t *testing.T) {
	o := &option{LogLevel: "info", Config: "c.cue", Workers: 1, QueueSize: 1, PerWorkerQPS: 1, Timeout: 1, RetryDelay: 0}
	require.ErrorContains(t, o.validate(), FlagRetryDelay)
}

func suspended(tm v1alpha1.TriggerMeta) v1alpha1.TriggerMeta {
	tm.Suspend = true
	return tm
}
