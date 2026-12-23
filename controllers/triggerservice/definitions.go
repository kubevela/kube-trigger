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

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/kubevela/kube-trigger/api/core/v1alpha1"
	standardv1alpha1 "github.com/kubevela/kube-trigger/api/v1alpha1"
	"github.com/kubevela/kube-trigger/pkg/definition"
)

// usersOf lists the TriggerServices whose actions name an ActionDefinition,
// so one applied or changed after them is picked up.
func (r *Reconciler) usersOf(ctx context.Context, o client.Object) []ctrl.Request {
	ad, ok := o.(*corev1alpha1.ActionDefinition)
	if !ok || ad.Namespace != definition.Namespace {
		return nil
	}
	list := &standardv1alpha1.TriggerServiceList{}
	if err := r.List(ctx, list); err != nil {
		log.FromContext(ctx).Error(err, "cannot list the TriggerServices that may name an ActionDefinition", "actionDefinition", ad.Name)
		return nil
	}
	var reqs []ctrl.Request
	for i := range list.Items {
		if uses(&list.Items[i], ad) {
			reqs = append(reqs, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
		}
	}
	return reqs
}

func uses(ts *standardv1alpha1.TriggerService, ad *corev1alpha1.ActionDefinition) bool {
	for _, t := range ts.Spec.Triggers {
		if t.Action.Type == ad.Name {
			return true
		}
	}
	return false
}
