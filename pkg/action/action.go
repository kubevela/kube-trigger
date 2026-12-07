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

package action

import (
	"context"
	"strconv"

	"cuelang.org/go/cue"
	"github.com/kubevela/pkg/cue/cuex"
	"github.com/kubevela/pkg/util/template/definition"
	"github.com/mitchellh/hashstructure/v2"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kubevela/kube-trigger/api/v1alpha1"
	"github.com/kubevela/kube-trigger/pkg/executor"
	"github.com/kubevela/kube-trigger/pkg/types"
)

// Job is the type of executor job.
type Job struct {
	sourceType string
	id         string
	context    any
	properties any
	template   string
}

var _ executor.Job = &Job{}

// New creates a new job. It will fetch cached Action instance from Registry
// using provided ActionMeta. sourceType and event will be passed to the Action.Run
// method. properties are the ones the job runs with, which may be meta's
// rendered for this event; the job's ID comes from meta as written, so jobs
// from one trigger share it.
func New(ctx context.Context, cli client.Client, meta v1alpha1.ActionMeta, properties *runtime.RawExtension, contextData map[string]interface{}) (*Job, error) {
	template, err := definition.NewTemplateLoader(ctx, cli).LoadTemplate(ctx, meta.Type, definition.WithType(types.DefinitionTypeTriggerAction))
	if err != nil {
		return nil, err
	}
	id, err := computeHash(meta)
	if err != nil {
		return nil, err
	}
	ret := Job{
		id:         id,
		template:   template.Compile(),
		sourceType: meta.Type,
		context:    contextData,
		properties: properties,
	}

	return &ret, nil
}

func computeHash(obj interface{}) (string, error) {
	// compute a hash value of any resource spec
	specHash, err := hashstructure.Hash(obj, hashstructure.FormatV2, nil)
	if err != nil {
		return "", err
	}
	specHashLabel := strconv.FormatUint(specHash, 16)
	return specHashLabel, nil
}

// Type return job type
func (j *Job) Type() string {
	return j.sourceType
}

// ID return job id
func (j *Job) ID() string {
	return j.id
}

// Run execute action
func (j *Job) Run(ctx context.Context) error {
	if err := checkProperties(ctx, j.template, j.properties, j.context); err != nil {
		return err
	}
	v, err := cuex.CompileStringWithOptions(ctx, j.template, cuex.WithExtraData("parameter", j.properties), cuex.WithExtraData("context", j.context))
	if err != nil {
		return err
	}
	if v.Err() != nil {
		return v.Err()
	}
	return nil
}

// checkProperties refuses properties that do not fit the action's parameter,
// before the action calls a provider. Compiling the action makes each call as
// it comes to it and reports an error only at the end. And a property that
// does not fit reads as one left out, so without this check an action would
// take its default and act on it before the job failed.
//
// It checks the parameter only: that what is given fits, and that a required
// field (name!: ...) is there. What an action refuses in its own template is
// the action's to guard: see bump-application-revision. So is a choice
// between structs that each need a field, which is not settled by checking.
func checkProperties(ctx context.Context, template string, properties, eventContext any) error {
	v, err := cuex.CompileStringWithOptions(ctx, template, cuex.WithExtraData("parameter", properties), cuex.WithExtraData("context", eventContext), cuex.DisableResolveProviderFunctions{})
	if err != nil {
		return err
	}
	parameter := v.LookupPath(cue.ParsePath("parameter"))
	if !parameter.Exists() {
		return nil
	}
	return parameter.Validate(cue.Final())
}

// AllowConcurrency returns whether the job allows concurrency.
func (j *Job) AllowConcurrency() bool {
	return false
}
