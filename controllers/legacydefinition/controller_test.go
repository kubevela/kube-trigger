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

package legacydefinition

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/kubevela/kube-trigger/api/core/v1alpha1"
	"github.com/kubevela/kube-trigger/pkg/definition"
)

func TestReconcileCopiesADefinition(t *testing.T) {
	old := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{"type": "trigger-action", "templates": map[string]interface{}{"main.cue": "x: 1"}},
	}}
	old.SetGroupVersionKind(definition.LegacyGVK)
	old.SetNamespace(definition.Namespace)
	old.SetName("trigger-action-label")
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(old).Build()
	r := &Reconciler{Client: cli}
	ctx := context.Background()

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: definition.Namespace, Name: "trigger-action-label"}})
	require.NoError(t, err)
	td := &corev1alpha1.TriggerDefinition{}
	require.NoError(t, cli.Get(ctx, client.ObjectKey{Namespace: definition.Namespace, Name: "label"}, td))
	require.Equal(t, corev1alpha1.TypeAction, td.Spec.Type)

	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: definition.Namespace, Name: "gone"}})
	require.NoError(t, err, "a deleted Definition is nothing to copy")
}
