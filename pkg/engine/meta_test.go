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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/kubevela/kube-trigger/api/v1alpha1"
)

func TestFromMetaCarriesTiming(t *testing.T) {
	tm := v1alpha1.TriggerMeta{
		Source: v1alpha1.Source{Type: SourceTypeResourceWatcher, Properties: &runtime.RawExtension{
			Raw: []byte(`{"apiVersion":"v1","kind":"Secret","namespace":"a"}`)}},
		Filter:      "true",
		Debounce:    &metav1.Duration{Duration: 5 * time.Second},
		Cooldown:    &metav1.Duration{Duration: time.Minute},
		Concurrency: "Forbid",
	}
	got, err := FromMeta("rotate", tm, nil)
	require.NoError(t, err)
	require.Equal(t, "rotate", got.Name)
	require.Equal(t, "true", got.Filter)
	require.NotNil(t, got.Source.Resource)
	require.Equal(t, 5*time.Second, got.Debounce)
	require.Equal(t, time.Minute, got.Cooldown)
	require.Equal(t, ConcurrencyForbid, got.Concurrency)
}

func TestFromMetaRefusesAnUnknownSource(t *testing.T) {
	_, err := FromMeta("x", v1alpha1.TriggerMeta{Source: v1alpha1.Source{Type: "no-such-source"}}, nil)
	require.Error(t, err)
}
