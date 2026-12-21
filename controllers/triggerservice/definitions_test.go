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
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/kubevela/kube-trigger/api/core/v1alpha1"
	standardv1alpha1 "github.com/kubevela/kube-trigger/api/v1alpha1"
)

func TestATriggerDefinitionReconcilesTheTriggerServicesThatNameIt(t *testing.T) {
	usesLabel := triggerService(nil, onSecret("", "label"))
	usesLabel.Name = "uses-label"
	usesOther := triggerService(nil, onSecret("", "other"))
	usesOther.Name = "uses-other"
	withWorker := triggerService(&standardv1alpha1.Worker{}, onSecret("", "other"))
	withWorker.Name = "with-worker"
	r := newEngineReconciler(t, usesLabel, usesOther, withWorker)
	td := func(ns, name string, typ corev1alpha1.TriggerDefinitionType) *corev1alpha1.TriggerDefinition {
		return &corev1alpha1.TriggerDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Spec: corev1alpha1.TriggerDefinitionSpec{Type: typ}}
	}
	names := func(td *corev1alpha1.TriggerDefinition) []string {
		var n []string
		for _, req := range r.usersOf(context.Background(), td) {
			n = append(n, req.Name)
		}
		return n
	}
	require.Equal(t, []string{"uses-label"}, names(td("vela-system", "label", corev1alpha1.TypeAction)))
	require.Equal(t, []string{"with-worker"}, names(td("vela-system", "default", corev1alpha1.TypeWorker)))
	require.Equal(t, []string{"with-worker"}, names(td("vela-system", "default", corev1alpha1.TypeAction)),
		"a type change reaches what named it as the other type")
	require.Empty(t, names(td("team-a", "label", corev1alpha1.TypeAction)), "only vela-system is read")
}
