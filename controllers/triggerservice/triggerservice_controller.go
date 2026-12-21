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

package triggerservice

import (
	"context"
	"fmt"
	"strconv"

	"cuelang.org/go/cue"
	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/json"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/kubevela/pkg/cue/cuex"
	"github.com/kubevela/pkg/util/slices"

	corev1alpha1 "github.com/kubevela/kube-trigger/api/core/v1alpha1"
	standardv1alpha1 "github.com/kubevela/kube-trigger/api/v1alpha1"
	"github.com/kubevela/kube-trigger/controllers/utils"
	"github.com/kubevela/kube-trigger/pkg/definition"
	"github.com/kubevela/kube-trigger/pkg/engine"
)

// Reconciler reconciles a TriggerService object.
type Reconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// CELExpressions lets workers render $( ) expressions in action
	// properties. With it on, a literal $( such as Kubernetes' own $(VAR) is
	// written $$(.
	CELExpressions bool
	// RequireCELExpressionOptIn keeps expressions to TriggerServices annotated
	// for them.
	RequireCELExpressionOptIn bool

	// Engine runs every TriggerService that names no worker in this process.
	// Nil gives each one a worker Deployment, as before the engine.
	Engine *engine.Engine

	statusEvents chan event.GenericEvent
	notices      *notices
}

// celExpressionsFor reports whether ts's worker renders $( ) expressions: on
// while the manager allows them, unless ts opts out, or, where opt-in is
// required, has not opted in.
func (r *Reconciler) celExpressionsFor(ts *standardv1alpha1.TriggerService) bool {
	if !r.CELExpressions {
		return false
	}
	switch ts.Annotations[standardv1alpha1.AnnotationCELExpressions] {
	case "false":
		return false
	case "true":
		return true
	}
	return !r.RequireCELExpressionOptIn
}

var (
	logger = logrus.WithField("controller", "trigger-service")
)

const (
	triggerNameLabel string = "trigger.oam.dev/name"
)

//+kubebuilder:rbac:groups=standard.oam.dev,resources=kubetriggerconfigs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=standard.oam.dev,resources=kubetriggerconfigs/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=standard.oam.dev,resources=kubetriggerconfigs/finalizers,verbs=update

//+kubebuilder:rbac:groups=standard.oam.dev,resources=kubetriggers,verbs=get;list
//+kubebuilder:rbac:groups=standard.oam.dev,resources=kubetriggers/status,verbs=get

//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;update

// Reconcile reconciles a TriggerService object.
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.12.1/pkg/reconcile
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ts := &standardv1alpha1.TriggerService{}
	logger = logger.WithField("trigger-service", req.NamespacedName)
	if err := r.Get(ctx, req.NamespacedName, ts); err != nil {
		if apierrors.IsNotFound(err) {
			r.removeFromEngine(req.NamespacedName)
			return ctrl.Result{}, nil
		}
		logger.Error(err, "failed to get TriggerService")
		return ctrl.Result{}, err
	}
	logger.Infof("Reconciling TriggerService %s", req.Name)
	if ts.GetDeletionTimestamp() != nil {
		r.removeFromEngine(req.NamespacedName)
		return ctrl.Result{}, nil
	}
	if r.Engine != nil && ts.Spec.Worker == nil {
		return r.reconcileInEngine(ctx, ts)
	}
	r.removeFromEngine(req.NamespacedName)
	if len(ts.Status.Triggers) > 0 || ts.Status.Summary != "" {
		// What the engine recorded says nothing of a worker's triggers.
		ts.Status = standardv1alpha1.TriggerServiceStatus{}
		if err := r.Status().Update(ctx, ts); err != nil {
			return ctrl.Result{}, err
		}
	}

	if err := r.handleTriggerConfig(ctx, ts); err != nil {
		logger.Error(err, "failed to handle trigger config")
		return ctrl.Result{}, err
	}

	deploymentList := &appsv1.DeploymentList{}
	if err := r.List(ctx, deploymentList, client.InNamespace(ts.Namespace), client.MatchingLabels(map[string]string{
		triggerNameLabel: ts.Name,
	})); err != nil {
		return ctrl.Result{}, err
	}
	// if no worker deployment exists, create a new one to run trigger
	if len(deploymentList.Items) == 0 {
		if err := r.createWorker(ctx, ts); err != nil {
			logger.Error(err, "failed to create worker deployment for trigger")
			return ctrl.Result{}, err
		}
		logger.Info("successfully create worker deployment for trigger")
	}

	return ctrl.Result{}, nil
}

func (r *Reconciler) createWorker(ctx context.Context, ts *standardv1alpha1.TriggerService) error {
	templateName := "default"
	opts := make([]cuex.CompileOption, 0)
	triggerService := map[string]string{
		"name":      ts.Name,
		"namespace": ts.Namespace,
	}
	// The worker's flag defaults to on, so the choice is passed either way.
	triggerService["celExpressions"] = strconv.FormatBool(r.celExpressionsFor(ts))
	opts = append(opts, cuex.WithExtraData("triggerService", triggerService))
	if ts.Spec.Worker != nil {
		if ts.Spec.Worker.Template != "" {
			templateName = ts.Spec.Worker.Template
		}
		opts = append(opts, cuex.WithExtraData("parameter", ts.Spec.Worker.Properties))
	}
	template, err := definition.Load(ctx, r.Client, corev1alpha1.TypeWorker, templateName)
	if err != nil {
		return err
	}
	v, err := cuex.CompileStringWithOptions(ctx, template, opts...)
	if err != nil {
		return err
	}
	if err := r.createRoles(ctx, ts, v); err != nil {
		return err
	}
	data, err := v.LookupPath(cue.ParsePath("deployment")).MarshalJSON()
	if err != nil {
		return err
	}
	deploy := &appsv1.Deployment{}
	if err := json.Unmarshal(data, deploy); err != nil {
		return err
	}
	utils.SetOwnerReference(deploy, ts)
	return r.Create(ctx, deploy)
}

func (r *Reconciler) createRoles(ctx context.Context, ts *standardv1alpha1.TriggerService, v cue.Value) error {
	saName, err := v.LookupPath(cue.ParsePath("parameter.serviceAccount")).String()
	if err != nil {
		return err
	}
	sa := &corev1.ServiceAccount{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: ts.Namespace, Name: saName}, sa); err != nil {
		if apierrors.IsNotFound(err) {
			sa = &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{
					Name:      saName,
					Namespace: ts.Namespace,
				},
			}
			utils.SetOwnerReference(sa, ts)
			if err := r.Create(ctx, sa); err != nil {
				return err
			}
		}
	} else {
		return err
	}
	role := &rbacv1.ClusterRoleBinding{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: "", Name: "kube-trigger"}, role); err != nil {
		return err
	}
	subject := rbacv1.Subject{
		Kind:      "ServiceAccount",
		Name:      saName,
		Namespace: ts.Namespace,
	}
	if !slices.Contains(role.Subjects, subject) {
		role.Subjects = append(role.Subjects, subject)
		return r.Update(ctx, role)
	}
	return nil
}

func (r *Reconciler) handleTriggerConfig(ctx context.Context, ts *standardv1alpha1.TriggerService) error {
	// Add TriggerService into ConfigMap
	jsonByte, err := json.Marshal(ts.Spec)
	if err != nil {
		return fmt.Errorf("failed to marshal TriggerService %s: %w", ts.Name, err)
	}
	key := fmt.Sprintf("%s.json", ts.Name)
	// Find TriggerInstance ConfigMap
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: ts.Namespace, Name: ts.Name}, cm); err != nil {
		if apierrors.IsNotFound(err) {
			cm = &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      ts.Name,
					Namespace: ts.Namespace,
				},
				Data: map[string]string{
					key: string(jsonByte),
				},
			}
			utils.SetOwnerReference(cm, ts)
			return r.Create(ctx, cm)
		}
		return fmt.Errorf("failed to get TriggerService ConfigMap: %w", err)
	}
	cm.Data[key] = string(jsonByte)
	logger.Infof("add config entry %s from cm %s", ts.Name, ts.Name)
	if err := r.Update(ctx, cm); err != nil {
		return err
	}
	return r.restartPod(ctx, ts)
}

func (r *Reconciler) restartPod(ctx context.Context, ts *standardv1alpha1.TriggerService) error {
	var err error

	pods := corev1.PodList{}
	err = r.List(ctx, &pods, client.InNamespace(ts.Namespace), client.MatchingLabels{
		triggerNameLabel: ts.Name,
	})
	if err != nil {
		return errors.Wrapf(err, "failed to list pods")
	}

	for _, pod := range pods.Items {
		err = r.Delete(ctx, pod.DeepCopy())
		logger.Infof("restarting TriggerInstance due to config changes")
		if err != nil {
			return errors.Wrapf(err, "cannot delete pod: %s/%s", pod.Namespace, pod.Name)
		}
	}

	return nil
}

func (r *Reconciler) removeFromEngine(key types.NamespacedName) {
	if r.Engine != nil {
		r.Engine.Remove(ownerOf(key, ""))
	}
}

// SetupWithManager sets up the controller with the Manager. Status writes do
// not reconcile: only a changed spec or annotation does, or the engine asking
// for a trigger's status to be written.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&standardv1alpha1.TriggerService{}, builder.WithPredicates(
			predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		Watches(&corev1alpha1.TriggerDefinition{}, handler.EnqueueRequestsFromMapFunc(r.usersOf))
	if r.Engine != nil {
		r.statusEvents = make(chan event.GenericEvent, 1024)
		r.notices = newNotices()
		b = b.WatchesRawSource(source.Channel(r.statusEvents, &handler.EnqueueRequestForObject{}))
		if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
			r.forwardStatus(ctx)
			return nil
		})); err != nil {
			return err
		}
	}
	return b.Complete(r)
}
