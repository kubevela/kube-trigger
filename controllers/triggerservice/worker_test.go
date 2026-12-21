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

package triggerservice

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	corev1alpha1 "github.com/kubevela/kube-trigger/api/core/v1alpha1"
	standardv1alpha1 "github.com/kubevela/kube-trigger/api/v1alpha1"
)

func defaultWorker(t *testing.T) *corev1alpha1.TriggerDefinition {
	t.Helper()
	b, err := os.ReadFile("../../config/definition/default.yaml")
	require.NoError(t, err)
	def := &corev1alpha1.TriggerDefinition{}
	require.NoError(t, yaml.Unmarshal(b, def))
	return def
}

// A worker Deployment of the same name in another namespace is not this
// TriggerService's worker.
func TestATriggerServiceGetsAWorkerWhenAnotherNamespaceHasOneOfItsName(t *testing.T) {
	ts := triggerService(&standardv1alpha1.Worker{}, onSecret("", "record"))
	ts.Namespace = "team-b"
	theirs := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Namespace: "team-a", Name: "redeploy", Labels: map[string]string{triggerNameLabel: "redeploy"},
	}}
	installed := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "kube-trigger"}}
	r := newEngineReconciler(t, ts, theirs, installed, defaultWorker(t))
	require.NoError(t, reconcile(t, r, ts))

	workers := &appsv1.DeploymentList{}
	require.NoError(t, r.List(context.Background(), workers, client.InNamespace("team-b")))
	require.Len(t, workers.Items, 1, "team-b gets its own worker")
}
