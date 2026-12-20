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
	"encoding/json"
	"fmt"

	"k8s.io/apimachinery/pkg/runtime"

	rwtypes "github.com/kubevela/kube-trigger/pkg/source/builtin/k8sresourcewatcher/types"
)

// resourceProperties are a resource-watcher's properties as written.
type resourceProperties struct {
	rwtypes.Config `json:",inline"`
	Name           string `json:"name,omitempty"`
}

// scheduleProperties are a cronjob's properties as written.
type scheduleProperties struct {
	Schedule string `json:"schedule"`
	TimeZone string `json:"timeZone,omitempty"`
}

// ParseSource reads a source as a TriggerService or an Application writes it:
// a type and its properties.
func ParseSource(typ string, properties *runtime.RawExtension) (Source, error) {
	var raw []byte
	if properties != nil {
		var err error
		if raw, err = properties.MarshalJSON(); err != nil {
			return Source{}, fmt.Errorf("properties of %s: %w", typ, err)
		}
	}
	if len(raw) == 0 || string(raw) == "null" {
		raw = []byte("{}")
	}
	switch typ {
	case SourceTypeResourceWatcher:
		p := resourceProperties{}
		if err := json.Unmarshal(raw, &p); err != nil {
			return Source{}, fmt.Errorf("properties of %s: %w", typ, err)
		}
		return Source{Resource: &ResourceSource{
			APIVersion:     p.APIVersion,
			Kind:           p.Kind,
			Namespace:      p.Namespace,
			Name:           p.Name,
			MatchingLabels: p.MatchingLabels,
			Events:         p.Events,
			Clusters:       p.Clusters,
		}}, nil
	case SourceTypeCron:
		p := scheduleProperties{}
		if err := json.Unmarshal(raw, &p); err != nil {
			return Source{}, fmt.Errorf("properties of %s: %w", typ, err)
		}
		return Source{Schedule: &ScheduleSource{Schedule: p.Schedule, TimeZone: p.TimeZone}}, nil
	default:
		return Source{}, fmt.Errorf("no source type %q: want %s or %s", typ, SourceTypeResourceWatcher, SourceTypeCron)
	}
}
