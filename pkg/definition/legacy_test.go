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
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/kubevela/kube-trigger/api/core/v1alpha1"
)

func legacy(ns, name, typ, main string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{"type": typ, "templates": map[string]interface{}{"main.cue": main}},
	}}
	u.SetGroupVersionKind(LegacyGVK)
	u.SetNamespace(ns)
	u.SetName(name)
	return u
}

func migrationClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func triggerDef(t *testing.T, cli client.Client, name string) *corev1alpha1.TriggerDefinition {
	t.Helper()
	td := &corev1alpha1.TriggerDefinition{}
	require.NoError(t, cli.Get(context.Background(), client.ObjectKey{Namespace: Namespace, Name: name}, td))
	return td
}

func TestMigrateCopiesUnderTheNewNameAndType(t *testing.T) {
	cli := migrationClient(t)
	ctx := context.Background()
	for _, c := range []struct {
		old, typ, name string
		want           corev1alpha1.TriggerDefinitionType
	}{
		{"trigger-action-patch-resource", "trigger-action", "patch-resource", corev1alpha1.TypeAction},
		{"trigger-worker-default", "trigger-worker", "default", corev1alpha1.TypeWorker},
		{"task", "trigger-action", "task", corev1alpha1.TypeAction},
	} {
		m, err := Migrate(ctx, cli, legacy(Namespace, c.old, c.typ, "x: 1"))
		require.NoError(t, err)
		require.Equal(t, Created, m, c.old)
		td := triggerDef(t, cli, c.name)
		require.Equal(t, c.want, td.Spec.Type)
		require.Equal(t, "x: 1", td.Spec.Templates["main.cue"])
		require.Equal(t, c.old, td.Annotations[MigratedFrom])
	}
}

func TestMigrateFollowsChangesToWhatItCopied(t *testing.T) {
	cli := migrationClient(t)
	ctx := context.Background()
	_, err := Migrate(ctx, cli, legacy(Namespace, "trigger-action-x", "trigger-action", "v: 1"))
	require.NoError(t, err)
	m, err := Migrate(ctx, cli, legacy(Namespace, "trigger-action-x", "trigger-action", "v: 1"))
	require.NoError(t, err)
	require.Equal(t, Unchanged, m)
	m, err = Migrate(ctx, cli, legacy(Namespace, "trigger-action-x", "trigger-action", "v: 2"))
	require.NoError(t, err)
	require.Equal(t, Updated, m)
	require.Equal(t, "v: 2", triggerDef(t, cli, "x").Spec.Templates["main.cue"])
}

func TestMigrateNeverTouchesATriggerDefinitionItDidNotCopy(t *testing.T) {
	mine := def(Namespace, "patch-resource", corev1alpha1.TypeAction, map[string]string{"main.cue": "mine: true"})
	cli := migrationClient(t, mine)
	m, err := Migrate(context.Background(), cli, legacy(Namespace, "trigger-action-patch-resource", "trigger-action", "old: true"))
	require.NoError(t, err)
	require.Equal(t, Kept, m)
	require.Equal(t, "mine: true", triggerDef(t, cli, "patch-resource").Spec.Templates["main.cue"])
}

func TestAPrefixedNameOutranksAnUnprefixedOne(t *testing.T) {
	ctx := context.Background()
	plain := legacy(Namespace, "task", "trigger-action", "plain: true")
	prefixed := legacy(Namespace, "trigger-action-task", "trigger-action", "prefixed: true")
	for _, order := range [][]*unstructured.Unstructured{{plain, prefixed}, {prefixed, plain}} {
		cli := migrationClient(t)
		for _, d := range order {
			_, err := Migrate(ctx, cli, d.DeepCopy())
			require.NoError(t, err)
		}
		td := triggerDef(t, cli, "task")
		require.Equal(t, "prefixed: true", td.Spec.Templates["main.cue"])
		require.Equal(t, "trigger-action-task", td.Annotations[MigratedFrom])
	}
}

func TestMigrateSkipsWhatKubeTriggerNeverRead(t *testing.T) {
	cli := migrationClient(t)
	for _, d := range []*unstructured.Unstructured{
		legacy("team-a", "trigger-action-x", "trigger-action", ""),
		legacy(Namespace, "something-else", "component", ""),
	} {
		m, err := Migrate(context.Background(), cli, d)
		require.NoError(t, err)
		require.Equal(t, Skipped, m)
	}
	list := &corev1alpha1.TriggerDefinitionList{}
	require.NoError(t, cli.List(context.Background(), list))
	require.Empty(t, list.Items)
}

func TestMigrateAll(t *testing.T) {
	cli := migrationClient(t,
		legacy(Namespace, "task", "trigger-action", "plain: true"),
		legacy(Namespace, "trigger-action-task", "trigger-action", "prefixed: true"),
		legacy(Namespace, "trigger-worker-default", "trigger-worker", "w: 1"))
	n, err := MigrateAll(context.Background(), cli)
	require.NoError(t, err)
	require.Equal(t, 3, n, "task twice, the prefixed one last, and the worker")
	require.Equal(t, "prefixed: true", triggerDef(t, cli, "task").Spec.Templates["main.cue"])
	require.Equal(t, corev1alpha1.TypeWorker, triggerDef(t, cli, "default").Spec.Type)

	n, err = MigrateAll(context.Background(), cli)
	require.NoError(t, err)
	require.Zero(t, n, "a second pass writes nothing")
}

func TestMigrateAllWithNoDefinitionCRD(t *testing.T) {
	cli := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return &meta.NoKindMatchError{GroupKind: LegacyGVK.GroupKind()}
		},
	}).Build()
	n, err := MigrateAll(context.Background(), cli)
	require.NoError(t, err)
	require.Zero(t, n)
}

func TestAnActionAndAWorkerOfOneNameDoNotOverwriteEachOther(t *testing.T) {
	ctx := context.Background()
	action := legacy(Namespace, "trigger-action-default", "trigger-action", "action: true")
	worker := legacy(Namespace, "trigger-worker-default", "trigger-worker", "worker: true")
	for _, order := range [][]*unstructured.Unstructured{{action, worker}, {worker, action}} {
		cli := migrationClient(t)
		first, err := Migrate(ctx, cli, order[0].DeepCopy())
		require.NoError(t, err)
		require.Equal(t, Created, first)
		second, err := Migrate(ctx, cli, order[1].DeepCopy())
		require.NoError(t, err)
		require.Equal(t, Kept, second)
		require.Equal(t, order[0].GetName(), triggerDef(t, cli, "default").Annotations[MigratedFrom])
	}
}

func TestACopyKeepsAttributesAndAnnotations(t *testing.T) {
	old := legacy(Namespace, "trigger-action-x", "trigger-action", "x: 1")
	require.NoError(t, unstructured.SetNestedField(old.Object, map[string]interface{}{"owner": "team-a"}, "spec", "attributes"))
	old.SetAnnotations(map[string]string{
		"team":            "a",
		lastAppliedConfig: `{"kind":"Definition"}`,
	})
	cli := migrationClient(t)
	_, err := Migrate(context.Background(), cli, old)
	require.NoError(t, err)
	td := triggerDef(t, cli, "x")
	require.JSONEq(t, `{"owner":"team-a"}`, string(td.Spec.Attributes.Raw))
	require.Equal(t, "a", td.Annotations["team"])
	require.NotContains(t, td.Annotations, lastAppliedConfig, "kubectl's record describes the Definition")

	require.NoError(t, unstructured.SetNestedField(old.Object, map[string]interface{}{"owner": "team-b"}, "spec", "attributes"))
	m, err := Migrate(context.Background(), cli, old)
	require.NoError(t, err)
	require.Equal(t, Updated, m)
	require.JSONEq(t, `{"owner":"team-b"}`, string(triggerDef(t, cli, "x").Spec.Attributes.Raw))
}

func TestACopyFollowsLabelsAndLargeNumbers(t *testing.T) {
	ctx := context.Background()
	cli := migrationClient(t)
	old := legacy(Namespace, "trigger-action-x", "trigger-action", "x: 1")
	old.SetLabels(map[string]string{"team": "a"})
	require.NoError(t, unstructured.SetNestedField(old.Object, map[string]interface{}{"id": int64(9007199254740993)}, "spec", "attributes"))
	_, err := Migrate(ctx, cli, old)
	require.NoError(t, err)

	old.SetLabels(map[string]string{"team": "b"})
	m, err := Migrate(ctx, cli, old)
	require.NoError(t, err)
	require.Equal(t, Updated, m, "a label change")
	require.Equal(t, "b", triggerDef(t, cli, "x").Labels["team"])

	require.NoError(t, unstructured.SetNestedField(old.Object, map[string]interface{}{"id": int64(9007199254740992)}, "spec", "attributes"))
	m, err = Migrate(ctx, cli, old)
	require.NoError(t, err)
	require.Equal(t, Updated, m, "integers past 2^53 that a float reads as equal")
}
