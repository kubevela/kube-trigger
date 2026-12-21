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

package main

import (
	"context"
	"flag"
	"os"
	"sync"
	"time"

	"github.com/kubevela/pkg/multicluster"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	corev1alpha1 "github.com/kubevela/kube-trigger/api/core/v1alpha1"
	standardv1alpha1 "github.com/kubevela/kube-trigger/api/v1alpha1"
	"github.com/kubevela/kube-trigger/controllers/legacydefinition"
	"github.com/kubevela/kube-trigger/controllers/triggerservice"
	"github.com/kubevela/kube-trigger/pkg/engine"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

//nolint:gochecknoinits
func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(standardv1alpha1.AddToScheme(scheme))
	utilruntime.Must(corev1alpha1.AddToScheme(scheme))
	//+kubebuilder:scaffold:scheme
}

func main() {
	var (
		metricsAddr          string
		enableLeaderElection bool
		probeAddr            string
	)

	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")

	var celExpressions, requireCELExpressionOptIn bool
	flag.BoolVar(&celExpressions, "enable-cel-expressions", true,
		"Let workers render $( ) CEL expressions in action properties, where a literal $( is written $$(. "+
			"A TriggerService annotated "+standardv1alpha1.AnnotationCELExpressions+": \"false\" opts out.")
	flag.BoolVar(&requireCELExpressionOptIn, "require-cel-expression-opt-in", false,
		"Only render expressions for TriggerServices annotated "+standardv1alpha1.AnnotationCELExpressions+": \"true\".")
	var useEngine, keepSecretData bool
	var watchNamespace string
	var engineWorkers int
	var actionTimeout time.Duration
	flag.BoolVar(&useEngine, "engine", true,
		"Run every TriggerService that names no worker in this process, sharing one watch per cluster and kind. "+
			"Off, each TriggerService gets a worker Deployment.")
	flag.BoolVar(&keepSecretData, "keep-secret-data", false,
		"Keep Secret values in the engine's watch cache. Off, each value is held as its hash, which filters can compare.")
	flag.StringVar(&watchNamespace, "watch-namespace", "",
		"Limit the engine's watches to one namespace, for an install without cluster-wide list rights.")
	flag.IntVar(&engineWorkers, "engine-workers", 4, "Actions the engine runs at once, across every TriggerService.")
	flag.DurationVar(&actionTimeout, "action-timeout", time.Minute, "How long one action may run.")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), managerOptions(metricsAddr, probeAddr, enableLeaderElection))
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	r := &triggerservice.Reconciler{
		Client:                    mgr.GetClient(),
		Scheme:                    mgr.GetScheme(),
		CELExpressions:            celExpressions,
		RequireCELExpressionOptIn: requireCELExpressionOptIn,
	}
	if useEngine {
		e, err := newEngine(mgr, engine.Options{
			Namespace:      watchNamespace,
			KeepSecretData: keepSecretData,
			Workers:        engineWorkers,
			Timeout:        actionTimeout,
			OnChange:       func(o engine.Owner) { r.Notify(o) },
		})
		if err != nil {
			setupLog.Error(err, "unable to create the trigger engine")
			os.Exit(1)
		}
		r.Engine = e
	}
	if err = r.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "TriggerService")
		os.Exit(1)
	}
	if watching, err := (&legacydefinition.Reconciler{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "legacy-definition")
		os.Exit(1)
	} else if watching {
		setupLog.Info("copying Definitions in vela-system to TriggerDefinitions")
	}
	//+kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// newEngine makes the trigger engine and adds it to mgr. Its clients reach
// other clusters through cluster-gateway, by the cluster named in the context.
func newEngine(mgr ctrl.Manager, opts engine.Options) (*engine.Engine, error) {
	clients, err := gatewayClients(mgr.GetConfig(), mgr.GetRESTMapper())
	if err != nil {
		return nil, err
	}
	opts.Clients = clients
	e, err := engine.New(opts)
	if err != nil {
		return nil, err
	}
	return e, mgr.Add(e)
}

func managerOptions(metricsAddr string, probeAddr string, enableLeaderElection bool) ctrl.Options {
	return ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "f3cd865e.oam.dev",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	}
}

// gatewayClients reaches every cluster through cluster-gateway. A cluster
// other than the local one gets a REST mapper of its own, discovered from that
// cluster, since a kind installed there may not be installed here.
func gatewayClients(cfg *rest.Config, local meta.RESTMapper) (engine.ClusterClients, error) {
	base := rest.CopyConfig(cfg)
	base.Wrap(multicluster.NewTransportWrapper())
	cli, err := dynamic.NewForConfig(base)
	if err != nil {
		return nil, err
	}
	var mu sync.Mutex
	mappers := map[string]meta.RESTMapper{}
	return func(_ context.Context, cluster string) (dynamic.Interface, meta.RESTMapper, error) {
		if cluster == "" || multicluster.IsLocal(cluster) {
			return cli, local, nil
		}
		mu.Lock()
		defer mu.Unlock()
		if m, ok := mappers[cluster]; ok {
			return cli, m, nil
		}
		// Discovery sends no context, so this config names the cluster itself.
		c := rest.CopyConfig(cfg)
		c.Wrap(multicluster.NewTransportWrapper(multicluster.ForCluster(cluster)))
		hc, err := rest.HTTPClientFor(c)
		if err != nil {
			return nil, nil, err
		}
		m, err := apiutil.NewDynamicRESTMapper(c, hc)
		if err != nil {
			return nil, nil, err
		}
		mappers[cluster] = m
		return cli, m, nil
	}, nil
}
