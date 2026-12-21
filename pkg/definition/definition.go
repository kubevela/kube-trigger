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

// Package definition reads the templates of TriggerDefinitions.
package definition

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/kubevela/kube-trigger/api/core/v1alpha1"
)

// Namespace is where TriggerDefinitions are read from.
const Namespace = "vela-system"

// mainTemplate is the template a TriggerDefinition runs.
const mainTemplate = "main.cue"

// Load returns the main template of the TriggerDefinition called name, which
// must be of type typ.
func Load(ctx context.Context, cli client.Reader, typ corev1alpha1.TriggerDefinitionType, name string) (string, error) {
	def := &corev1alpha1.TriggerDefinition{}
	if err := cli.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: name}, def); err != nil {
		if apierrors.IsNotFound(err) {
			return "", fmt.Errorf("no TriggerDefinition %s in %s", name, Namespace)
		}
		return "", err
	}
	if def.Spec.Type != typ {
		return "", fmt.Errorf("TriggerDefinition %s is of type %s, not %s", name, def.Spec.Type, typ)
	}
	t, ok := def.Spec.Templates[mainTemplate]
	if !ok {
		return "", fmt.Errorf("TriggerDefinition %s has no %s", name, mainTemplate)
	}
	return t, nil
}
