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

package definition

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/kubevela/kube-trigger/api/core/v1alpha1"
)

func def(ns, name string, templates map[string]string) *corev1alpha1.ActionDefinition {
	return &corev1alpha1.ActionDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: corev1alpha1.ActionDefinitionSpec{Templates: templates}}
}

func TestLoadAction(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		def(Namespace, "record-event", map[string]string{"main.cue": "parameter: {}"}),
		def(Namespace, "empty", map[string]string{"other.cue": ""}),
		def("team-a", "elsewhere", map[string]string{"main.cue": ""}),
	).Build()
	ctx := context.Background()

	got, err := LoadAction(ctx, cli, "record-event")
	require.NoError(t, err)
	require.Equal(t, "parameter: {}", got)

	_, err = LoadAction(ctx, cli, "empty")
	require.ErrorContains(t, err, "no main.cue")
	_, err = LoadAction(ctx, cli, "elsewhere")
	require.ErrorContains(t, err, "no ActionDefinition elsewhere in vela-system", "only vela-system is read")
	_, err = LoadAction(ctx, cli, "trigger-action-record-event")
	require.Error(t, err, "the old prefixed name is not looked for")
}
