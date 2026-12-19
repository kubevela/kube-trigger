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

package action

import (
	"context"

	"github.com/kubevela/pkg/cue/cuex"
	"github.com/kubevela/pkg/util/template/definition"
	"github.com/pkg/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kubevela/kube-trigger/api/v1alpha1"
	"github.com/kubevela/kube-trigger/pkg/engine"
	"github.com/kubevela/kube-trigger/pkg/expression"
	"github.com/kubevela/kube-trigger/pkg/types"
)

// CUEAction is a trigger-action Definition as the engine runs it. Its
// template is loaded and its property expressions planned once, when the
// trigger is synced, not on every event.
type CUEAction struct {
	meta     v1alpha1.ActionMeta
	template string
	props    *expression.Properties
}

var _ engine.Action = &CUEAction{}

// NewCUEAction loads meta's Definition. celExpressions renders $( ) in its
// properties for each event.
func NewCUEAction(ctx context.Context, cli client.Client, meta v1alpha1.ActionMeta, celExpressions bool) (*CUEAction, error) {
	template, err := definition.NewTemplateLoader(ctx, cli).LoadTemplate(ctx, meta.Type, definition.WithType(types.DefinitionTypeTriggerAction))
	if err != nil {
		return nil, errors.WithMessagef(err, "no such action found: %s", meta.Type)
	}
	a := &CUEAction{meta: meta, template: template.Compile()}
	if celExpressions {
		if a.props, err = expression.NewProperties(meta.Properties); err != nil {
			return nil, errors.WithMessagef(err, "properties of action %s", meta.Type)
		}
	}
	return a, nil
}

// Run renders the properties for ev and runs the template.
func (a *CUEAction) Run(ctx context.Context, ev engine.Event) error {
	properties := a.meta.Properties
	if a.props != nil {
		rendered, err := a.props.Eval(ctx, ev.Context)
		if err != nil {
			return errors.WithMessagef(err, "properties of action %s", a.meta.Type)
		}
		properties = rendered
	}
	if err := checkProperties(ctx, a.template, properties, ev.Context); err != nil {
		return err
	}
	v, err := cuex.CompileStringWithOptions(ctx, a.template, cuex.WithExtraData("parameter", properties), cuex.WithExtraData("context", ev.Context))
	if err != nil {
		return err
	}
	return v.Err()
}
