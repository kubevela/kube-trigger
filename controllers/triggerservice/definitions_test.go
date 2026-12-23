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
)

func TestAnActionDefinitionReconcilesTheTriggerServicesThatNameIt(t *testing.T) {
	usesLabel := triggerService(nil, onSecret("", "label"))
	usesLabel.Name = "uses-label"
	usesOther := triggerService(nil, onSecret("", "other"))
	usesOther.Name = "uses-other"
	r := newEngineReconciler(t, usesLabel, usesOther)
	ad := func(ns, name string) *corev1alpha1.ActionDefinition {
		return &corev1alpha1.ActionDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
	}
	names := func(ad *corev1alpha1.ActionDefinition) []string {
		var n []string
		for _, req := range r.usersOf(context.Background(), ad) {
			n = append(n, req.Name)
		}
		return n
	}
	require.Equal(t, []string{"uses-label"}, names(ad("vela-system", "label")))
	require.Empty(t, names(ad("team-a", "label")), "only vela-system is read")
}
