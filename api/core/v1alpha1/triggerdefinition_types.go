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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// TriggerDefinitionType says what a TriggerDefinition's template is for.
// +kubebuilder:validation:Enum=action;worker;source
type TriggerDefinitionType string

const (
	// TypeAction is an action a trigger runs, named by its action's type.
	TypeAction TriggerDefinitionType = "action"
	// TypeWorker renders the worker Deployment of a TriggerService that names
	// a worker.
	TypeWorker TriggerDefinitionType = "worker"
	// TypeSource is a source a trigger watches.
	TypeSource TriggerDefinitionType = "source"
)

// TriggerDefinition is a CUE template kube-trigger runs: an action, a worker
// or a source, found by its name in vela-system.
// +kubebuilder:object:root=true
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.type`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type TriggerDefinition struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec TriggerDefinitionSpec `json:"spec"`
}

// TriggerDefinitionSpec is a TriggerDefinition's type and templates.
type TriggerDefinitionSpec struct {
	Type TriggerDefinitionType `json:"type"`
	// Templates by file name; main.cue is the one run.
	Templates map[string]string `json:"templates"`
	// +optional
	// +nullable
	// +kubebuilder:pruning:PreserveUnknownFields
	Attributes *runtime.RawExtension `json:"attributes,omitempty"`
}

// +kubebuilder:object:root=true

// TriggerDefinitionList is a list of TriggerDefinitions.
type TriggerDefinitionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TriggerDefinition `json:"items"`
}
