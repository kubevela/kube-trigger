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
	"github.com/kubevela/kube-trigger/api/v1alpha1"
)

// FromMeta is the engine trigger a TriggerService or a kube-trigger config
// declares, running action. Suspend is the caller's to honour, by leaving the
// trigger out.
func FromMeta(name string, tm v1alpha1.TriggerMeta, action Action) (Trigger, error) {
	src, err := ParseSource(tm.Source.Type, tm.Source.Properties)
	if err != nil {
		return Trigger{}, err
	}
	t := Trigger{Name: name, Source: src, Filter: tm.Filter, Action: action, Concurrency: Concurrency(tm.Concurrency)}
	if tm.Debounce != nil {
		t.Debounce = tm.Debounce.Duration
	}
	if tm.Cooldown != nil {
		t.Cooldown = tm.Cooldown.Duration
	}
	return t, nil
}
