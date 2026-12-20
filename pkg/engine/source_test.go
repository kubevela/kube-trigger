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

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	rwtypes "github.com/kubevela/kube-trigger/pkg/source/builtin/k8sresourcewatcher/types"
)

func TestParseSource(t *testing.T) {
	raw := func(s string) *runtime.RawExtension { return &runtime.RawExtension{Raw: []byte(s)} }

	got, err := ParseSource(SourceTypeResourceWatcher, raw(`{"apiVersion":"v1","kind":"Secret","namespace":"shop",
		"name":"db","matchingLabels":{"a":"b"},"events":["update"],"clusters":["c1"]}`))
	require.NoError(t, err)
	require.Equal(t, Source{Resource: &ResourceSource{APIVersion: "v1", Kind: "Secret", Namespace: "shop", Name: "db",
		MatchingLabels: map[string]string{"a": "b"}, Events: []rwtypes.EventType{rwtypes.EventTypeUpdate}, Clusters: []string{"c1"}}}, got)

	got, err = ParseSource(SourceTypeCron, raw(`{"schedule":"0 2 * * *","timeZone":"Europe/Dublin"}`))
	require.NoError(t, err)
	require.Equal(t, Source{Schedule: &ScheduleSource{Schedule: "0 2 * * *", TimeZone: "Europe/Dublin"}}, got)

	_, err = ParseSource("webhook-trigger", nil)
	require.ErrorContains(t, err, "no source type")
	_, err = ParseSource(SourceTypeCron, raw(`{"schedule":5}`))
	require.Error(t, err)
}

func TestParseSourceReadsAnObjectExtension(t *testing.T) {
	got, err := ParseSource(SourceTypeCron, &runtime.RawExtension{Object: &unstructured.Unstructured{
		Object: map[string]interface{}{"schedule": "0 2 * * *"}}})
	require.NoError(t, err)
	require.Equal(t, "0 2 * * *", got.Schedule.Schedule)
}

func TestAScheduleWithItsOwnTimeZoneKeepsIt(t *testing.T) {
	s := ScheduleSource{Schedule: "TZ=Asia/Tokyo 0 2 * * *", TimeZone: "Europe/Dublin"}
	require.Equal(t, "TZ=Asia/Tokyo 0 2 * * *", scheduleSpec(s))
	require.NoError(t, Check(Trigger{Name: "x", Source: Source{Schedule: &s}, Action: &recorder{}}))
}

func TestParseSourceRefusesBadProperties(t *testing.T) {
	for _, typ := range []string{SourceTypeResourceWatcher, SourceTypeCron} {
		_, err := ParseSource(typ, &runtime.RawExtension{Raw: []byte(`{"kind": 1, "schedule": 1}`)})
		require.ErrorContains(t, err, "properties of "+typ)
	}
	_, err := ParseSource("webhook", nil)
	require.Error(t, err)
	got, err := ParseSource(SourceTypeCron, nil)
	require.NoError(t, err, "no properties read as none")
	require.Empty(t, got.Schedule.Schedule)
}
