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

// Package legacydefinition copies the Definitions kube-trigger read before
// TriggerDefinition, for the release that still installs both CRDs.
package legacydefinition

import (
	"context"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/kubevela/kube-trigger/pkg/definition"
)

// Reconciler copies each Definition in vela-system to its TriggerDefinition
// as it is created or changed.
type Reconciler struct {
	client.Client
}

//+kubebuilder:rbac:groups=core.oam.dev,resources=definitions,verbs=get;list;watch
//+kubebuilder:rbac:groups=core.oam.dev,resources=triggerdefinitions,verbs=get;list;watch;create;update

// Reconcile copies one Definition.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	old := &unstructured.Unstructured{}
	old.SetGroupVersionKind(definition.LegacyGVK)
	if err := r.Get(ctx, req.NamespacedName, old); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	m, err := definition.Migrate(ctx, r.Client, old)
	if err != nil {
		return ctrl.Result{}, err
	}
	switch m {
	case definition.Created, definition.Updated:
		log.FromContext(ctx).Info("copied Definition to TriggerDefinition", "definition", old.GetName(), "result", m)
	case definition.Kept:
		log.FromContext(ctx).Info("TriggerDefinition of this name already exists, Definition not copied", "definition", old.GetName())
	}
	return ctrl.Result{}, nil
}

// SetupWithManager watches Definitions in vela-system. With no Definition CRD
// installed there is nothing to copy, and it reports false.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) (bool, error) {
	if _, err := mgr.GetRESTMapper().RESTMapping(definition.LegacyGVK.GroupKind(), definition.LegacyGVK.Version); err != nil {
		if meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, err
	}
	old := &unstructured.Unstructured{}
	old.SetGroupVersionKind(definition.LegacyGVK)
	return true, ctrl.NewControllerManagedBy(mgr).
		Named("legacy-definition").
		For(old, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return o.GetNamespace() == definition.Namespace
		}))).
		Complete(r)
}
