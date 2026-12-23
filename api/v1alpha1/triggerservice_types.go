/*
Copyright 2022 The KubeVela Authors.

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
	runtime "k8s.io/apimachinery/pkg/runtime"
)

// TriggerServiceSpec defines the desired state of TriggerService.
type TriggerServiceSpec struct {
	Worker *Worker `json:"worker,omitempty"`
	// Config for kube-trigger
	Triggers []TriggerMeta `json:"triggers"`
}

// AnnotationCELExpressions sets whether one TriggerService's worker renders $( )
// expressions in its actions' properties: "false" opts it out, and "true" opts
// it in where the manager requires opt-in. Any other value leaves the manager's
// default. It takes effect when the TriggerService's worker is next created.
const AnnotationCELExpressions = "trigger.oam.dev/cel-expressions"

// +kubebuilder:object:root=true

// TriggerService is the Schema for the kubetriggerconfigs API.
// +kubebuilder:subresource:status
// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:resource:shortName={ts}
// +kubebuilder:printcolumn:name="Triggers",type=string,JSONPath=`.status.summary`
// +kubebuilder:printcolumn:name="Last Fired",type=date,JSONPath=`.status.lastFired`
// +kubebuilder:printcolumn:name="Failing",type=integer,JSONPath=`.status.failing`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type TriggerService struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec TriggerServiceSpec `json:"spec,omitempty"`
	// +optional
	Status TriggerServiceStatus `json:"status,omitempty"`
}

// TriggerServiceStatus is what the manager knows about each trigger. Only a
// TriggerService run by the manager, with no worker, has it.
type TriggerServiceStatus struct {
	// +optional
	Triggers []TriggerStatus `json:"triggers,omitempty"`
	// LastFired is when any of its triggers last fired.
	// +optional
	LastFired *metav1.Time `json:"lastFired,omitempty"`
	// Failing counts the triggers that cannot start, or whose last action
	// failed.
	// +optional
	Failing int `json:"failing"`
	// Summary counts the triggers, and those suspended, such as "3 (1 suspended)".
	// +optional
	Summary string `json:"summary,omitempty"`
}

// TriggerStatus is one trigger's state.
type TriggerStatus struct {
	Name string `json:"name"`
	// +optional
	LastFired *metav1.Time `json:"lastFired,omitempty"`
	// LastResult is Succeeded, Failed, or Dropped for an event refused while
	// the last one ran or the queue was full.
	// +optional
	LastResult string `json:"lastResult,omitempty"`
	// +optional
	LastError string `json:"lastError,omitempty"`
	// +optional
	NextFire *metav1.Time `json:"nextFire,omitempty"`
	// Waiting says why the trigger cannot fire yet, such as a kind that is
	// not installed.
	// +optional
	Waiting string `json:"waiting,omitempty"`
	// Error is why the trigger could not be started.
	// +optional
	Error string `json:"error,omitempty"`
	// Suspended is true while spec.triggers[].suspend is.
	// +optional
	Suspended bool `json:"suspended,omitempty"`
	// Observed is what a poll source last found, such as a chart version.
	// +optional
	Observed map[string]string `json:"observed,omitempty"`
	// History is the trigger's last five firings, newest first, those dropped
	// included.
	// +optional
	History []TriggerFiring `json:"history,omitempty"`
}

// TriggerFiring is one event that passed a trigger's filter.
type TriggerFiring struct {
	// Time the event was handed to the action, or dropped.
	Time metav1.Time `json:"time"`
	// Result is Succeeded, Failed or Dropped.
	Result string `json:"result"`
	// +optional
	Error string `json:"error,omitempty"`
}

// +kubebuilder:object:root=true

// TriggerServiceList contains a list of TriggerService.
type TriggerServiceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TriggerService `json:"items"`
}

// TriggerMeta is the meta data of a trigger.
type TriggerMeta struct {
	// Name is unique in its TriggerService; it defaults to trigger-<index>.
	// Naming a trigger keeps its watch when triggers before it are removed.
	// +optional
	Name   string `json:"name,omitempty"`
	Source Source `json:"source"`
	// +optional
	Filter string     `json:"filter,omitempty"`
	Action ActionMeta `json:"action"`
	// Debounce fires once for a burst of changes to one object, after it has
	// been quiet this long.
	// +optional
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('0s')",message="cannot be negative"
	Debounce *metav1.Duration `json:"debounce,omitempty"`
	// Cooldown drops an event that comes less than this long after the
	// trigger last fired.
	// +optional
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('0s')",message="cannot be negative"
	Cooldown *metav1.Duration `json:"cooldown,omitempty"`
	// Concurrency is Forbid, to drop an event while the last action runs, or
	// Allow. Unset runs them one after another.
	// +optional
	// +kubebuilder:validation:Enum=Allow;Forbid
	Concurrency string `json:"concurrency,omitempty"`
	// Suspend stops the trigger firing without removing it.
	// +optional
	Suspend bool `json:"suspend,omitempty"`
}

// ActionMeta is what users type in their configurations, specifying what action
// they want to use and what properties they provided.
type ActionMeta struct {
	// Type is the type (identifier) of this action.
	Type string `json:"type"`

	// Properties are user-provided parameters. You should parse it yourself.
	// +kubebuilder:pruning:PreserveUnknownFields
	Properties *runtime.RawExtension `json:"properties,omitempty"`
}

// Source defines the Source of trigger.
type Source struct {
	Type string `json:"type"`
	// +kubebuilder:pruning:PreserveUnknownFields
	Properties *runtime.RawExtension `json:"properties"`
}

// Worker runs the TriggerService's triggers in a Deployment of its own, from
// kube-trigger's worker template.
type Worker struct {
	// Properties are the worker template's parameters.
	// +kubebuilder:pruning:PreserveUnknownFields
	Properties *runtime.RawExtension `json:"properties,omitempty"`
}

const (
	// SourceTypeResourceWatcher is the source type for K8sResourceWatcher.
	SourceTypeResourceWatcher string = "resource-watcher"
	// SourceTypeWebhookTrigger is the source type for WebhookTrigger.
	SourceTypeWebhookTrigger string = "webhook-trigger"
)
