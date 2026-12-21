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

package definition

import (
	"context"
	"fmt"
	"maps"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/kubevela/kube-trigger/api/core/v1alpha1"
)

// LegacyGVK is the generic Definition kube-trigger read before TriggerDefinition.
var LegacyGVK = schema.GroupVersionKind{Group: "core.oam.dev", Version: "v1alpha1", Kind: "Definition"}

// MigratedFrom names the Definition a TriggerDefinition was copied from.
const MigratedFrom = "trigger.oam.dev/migrated-from"

// legacyTypes maps a Definition's type to a TriggerDefinition's, with the
// prefix its name may carry.
var legacyTypes = map[string]struct {
	typ    corev1alpha1.TriggerDefinitionType
	prefix string
}{
	"trigger-action": {corev1alpha1.TypeAction, "trigger-action-"},
	"trigger-worker": {corev1alpha1.TypeWorker, "trigger-worker-"},
}

// Migration is what Migrate did with one Definition.
type Migration string

const (
	// Skipped is a Definition kube-trigger never read: another namespace or type.
	Skipped Migration = "skipped"
	// Created is a Definition copied to a new TriggerDefinition.
	Created Migration = "created"
	// Updated is a Definition whose copy took its changes.
	Updated Migration = "updated"
	// Unchanged is a Definition its copy already matches.
	Unchanged Migration = "unchanged"
	// Kept is a Definition whose name a TriggerDefinition it did not make
	// already has; that TriggerDefinition is left as it is.
	Kept Migration = "kept"
)

// Migrate copies old, a Definition, to the TriggerDefinition kube-trigger now
// reads: its name without the trigger-action- or trigger-worker- prefix, and
// its type as action or worker. A TriggerDefinition it did not copy is never
// changed, and a prefixed name takes the copy from an unprefixed one, as the
// old lookup tried it first. old itself is left in place.
func Migrate(ctx context.Context, cli client.Client, old *unstructured.Unstructured) (Migration, error) {
	if old.GetNamespace() != Namespace {
		return Skipped, nil
	}
	typ, _, _ := unstructured.NestedString(old.Object, "spec", "type")
	legacy, ok := legacyTypes[typ]
	if !ok {
		return Skipped, nil
	}
	templates, _, err := unstructured.NestedStringMap(old.Object, "spec", "templates")
	if err != nil {
		return Skipped, fmt.Errorf("definition %s: templates: %w", old.GetName(), err)
	}
	name := strings.TrimPrefix(old.GetName(), legacy.prefix)
	spec := corev1alpha1.TriggerDefinitionSpec{Type: legacy.typ, Templates: templates}

	cur := &corev1alpha1.TriggerDefinition{}
	err = cli.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: name}, cur)
	switch {
	case apierrors.IsNotFound(err):
		td := &corev1alpha1.TriggerDefinition{Spec: spec}
		td.Namespace, td.Name = Namespace, name
		td.Labels = maps.Clone(old.GetLabels())
		td.Annotations = map[string]string{MigratedFrom: old.GetName()}
		if err := cli.Create(ctx, td); err != nil {
			return Skipped, err
		}
		return Created, nil
	case err != nil:
		return Skipped, err
	}
	from, copied := cur.Annotations[MigratedFrom]
	if !copied {
		return Kept, nil
	}
	// A prefixed name outranks the unprefixed one it was copied from.
	outranks := from == name && old.GetName() != name
	if from != old.GetName() && !outranks {
		return Kept, nil
	}
	if from == old.GetName() && equalSpec(cur.Spec, spec) {
		return Unchanged, nil
	}
	cur.Spec = spec
	cur.Annotations[MigratedFrom] = old.GetName()
	if err := cli.Update(ctx, cur); err != nil {
		return Skipped, err
	}
	return Updated, nil
}

func equalSpec(a, b corev1alpha1.TriggerDefinitionSpec) bool {
	return a.Type == b.Type && maps.Equal(a.Templates, b.Templates)
}

// MigrateAll copies every Definition in vela-system, reporting how many
// TriggerDefinitions it wrote. With no Definition CRD installed there is
// nothing to copy.
func MigrateAll(ctx context.Context, cli client.Client) (int, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(LegacyGVK.GroupVersion().WithKind(LegacyGVK.Kind + "List"))
	if err := cli.List(ctx, list, client.InNamespace(Namespace)); err != nil {
		if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
			return 0, nil
		}
		return 0, err
	}
	// Unprefixed names first, so a prefixed one, which outranks it, is copied last.
	items := list.Items
	written := 0
	for _, pass := range []bool{false, true} {
		for i := range items {
			if hasLegacyPrefix(items[i].GetName()) != pass {
				continue
			}
			m, err := Migrate(ctx, cli, &items[i])
			if err != nil {
				return written, err
			}
			if m == Created || m == Updated {
				written++
			}
		}
	}
	return written, nil
}

func hasLegacyPrefix(name string) bool {
	for _, l := range legacyTypes {
		if strings.HasPrefix(name, l.prefix) {
			return true
		}
	}
	return false
}
