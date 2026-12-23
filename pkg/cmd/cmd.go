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

package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/uuid"
	v1 "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	ctrl "sigs.k8s.io/controller-runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kubevela/kube-trigger/api/v1alpha1"
	"github.com/kubevela/kube-trigger/pkg/action"
	"github.com/kubevela/kube-trigger/pkg/config"
	"github.com/kubevela/kube-trigger/pkg/definition"
	"github.com/kubevela/kube-trigger/pkg/engine"
	"github.com/kubevela/kube-trigger/pkg/eventhandler"
	"github.com/kubevela/kube-trigger/pkg/executor"
	"github.com/kubevela/kube-trigger/pkg/source/builtin/k8sresourcewatcher"
	sourceregistry "github.com/kubevela/kube-trigger/pkg/source/registry"
	"github.com/kubevela/kube-trigger/pkg/source/types"
	"github.com/kubevela/kube-trigger/pkg/util/client"
	"github.com/kubevela/kube-trigger/pkg/version"
)

// nolint:revive
const (
	FlagLogLevel = "log-level"
	// FlagCELExpressions turns on $( ) expressions in action properties.
	FlagCELExpressions = "enable-cel-expressions"
	FlagConfig         = "config"
	FlagConfigShort    = "c"

	FlagQueueSize    = "queue-size"
	FlagWorkers      = "workers"
	FlagPerWorkerQPS = "per-worker-qps"
	FlagMaxRetry     = "max-retry"
	FlagRetryDelay   = "retry-delay"
	FlagActionRetry  = "action-retry"
	FlagTimeout      = "timeout"

	FlagRegistrySize = "registry-size"
	FlagEngine       = "engine"
	FlagKeepSecrets  = "keep-secret-data"

	FlagLeaderElect                 = "leader-elect"
	FlagLeaderElectionLeaseDuration = "leader-election-lease-duration"
	FlagLeaderElectionRenewDeadline = "leader-election-renew-deadline"
	FlagLeaderElectionRetryPeriod   = "leader-election-retry-period"
)

const (
	cmdLongHelp = `kube-trigger can watch events and run actions accordingly.

All command-line options can be specified as environment variables, which are defined by the command-line option, 
capitalized, with all -’s replaced with _’s.

For example, $LOG_LEVEL can be used in place of --log-level

Options have a priority like this: cli-flags > env > default-values`
)

var (
	logger               = logrus.WithField("kubetrigger", "main")
	opt                  = newOption()
	enableLeaderElection bool

	leaseDuration time.Duration
	renewDeadline time.Duration
	retryPeriod   time.Duration
)

// NewCommand news a command
func NewCommand() *cobra.Command {
	c := &cobra.Command{
		Use:  "kubetrigger",
		Long: cmdLongHelp,
		RunE: runCli,
		PreRunE: func(c *cobra.Command, _ []string) error {
			logger.Infof("kube-trigger version=%s", version.Version)
			fromEnv, err := applyEnv(c.Flags(), logger.Warnf)
			if err != nil {
				return err
			}
			if err := opt.validate(); err != nil {
				if len(fromEnv) > 0 {
					return fmt.Errorf("%w (options set from the environment: %s)", err, strings.Join(fromEnv, ", "))
				}
				return err
			}
			return nil
		},
	}
	c.AddCommand(newVersionCommand())
	addFlags(opt, c.Flags())
	return c
}

func newVersionCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "version",
		Short: "show kube-trigger version and exit",
		Run: func(_ *cobra.Command, _ []string) {
			//nolint:forbidigo // print version
			fmt.Println(version.Version)
		},
	}
	return c
}

//nolint:lll
func addFlags(opt *option, f *pflag.FlagSet) {
	f.StringVarP(&opt.Config, FlagConfig, FlagConfigShort, defaultConfig, "Path to config file or directory. If a directory is provided, all files inside that directory will be combined together. Supported file formats are: json, yaml, and cue.")
	f.StringVar(&opt.LogLevel, FlagLogLevel, defaultLogLevel, "Log level")
	f.IntVar(&opt.QueueSize, FlagQueueSize, defaultQueueSize, "Queue size for running actions, this is shared between all watchers")
	f.IntVar(&opt.Workers, FlagWorkers, defaultWorkers, "Number of workers for running actions, this is shared between all watchers")
	f.IntVar(&opt.PerWorkerQPS, FlagPerWorkerQPS, defaultPerWorkerQPS, "Long-term QPS limiting per worker, this is shared between all watchers")
	f.IntVar(&opt.MaxRetry, FlagMaxRetry, defaultMaxRetry, "Retry count after action failed, valid only when action retrying is enabled")
	f.IntVar(&opt.RetryDelay, FlagRetryDelay, defaultRetryDelay, "First delay to retry actions in seconds, subsequent delay will grow exponentially")
	f.IntVar(&opt.Timeout, FlagTimeout, defaultTimeout, "Timeout for running each action")
	f.IntVar(&opt.RegistrySize, FlagRegistrySize, defaultRegistrySize, "Has no effect")
	// The flag is unknown only if the line above is removed.
	_ = f.MarkDeprecated(FlagRegistrySize, "it has no effect: the cache it sized no longer exists")
	f.BoolVar(&opt.Engine, FlagEngine, true, "Run the triggers in the shared engine: one watch per cluster and kind, one poll per target, debounce and cooldown. Off, the per-source loop of earlier releases runs them")
	f.BoolVar(&opt.KeepSecretData, FlagKeepSecrets, false, "With --engine, keep Secret values in the watch cache. Off, each value is held as its hash, so a filter sees that it changed but not what it is")
	f.BoolVar(&opt.ActionRetry, FlagActionRetry, defaultActionRetry, "Re-run an action if it fails, up to --max-retry times")
	f.BoolVar(&opt.CELExpressions, FlagCELExpressions, true, "Render $( ) CEL expressions in action properties, where a literal $( is written $$(. A filter that is a single $( ) is CEL either way")
	f.StringVar(&k8sresourcewatcher.MultiClusterConfigType, "multi-cluster-config-type", k8sresourcewatcher.TypeClusterGateway, "Multi-cluster config type, supported types: cluster-gateway, cluster-gateway-kubeconfig")
	f.BoolVar(&enableLeaderElection, FlagLeaderElect, false, "Enable leader election for kube-trigger. Enabling this will ensure there is only one active kube-trigger.")
	f.DurationVar(&leaseDuration, FlagLeaderElectionLeaseDuration, defaultLeaseDuration, "The duration that non-leader candidates will wait to force acquire leadership.")
	f.DurationVar(&renewDeadline, FlagLeaderElectionRenewDeadline, defaultRenewDeadline, "The duration that the acting controlplane will retry refreshing leadership before giving up.")
	f.DurationVar(&retryPeriod, FlagLeaderElectionRetryPeriod, defaultRetryPeriod, "The duration the LeaderElector clients should wait between tries of actions.")
}

func runCli(cmd *cobra.Command, _ []string) error {
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()
	r := NewRunner()
	if err := r.Start(ctx); err != nil {
		return err
	}
	// Listen to termination signals.
	sigterm := make(chan os.Signal, 1)
	signal.Notify(sigterm, syscall.SIGTERM, syscall.SIGINT)
	select {
	case err := <-r.Err():
		logger.Errorf("runner stop with err: %v", err)
		return err
	case <-ctx.Done():
		logger.Infof("context cancelled, stopping")
	case <-sigterm:
		logger.Infof("received termination signal, stopping")
	}
	return nil
}

func run(ctx context.Context) error {
	// Set log level. No need to check error, we validated it previously.
	level, _ := logrus.ParseLevel(opt.LogLevel)
	logrus.SetLevel(level)

	cli, err := client.GetClient()
	if err != nil {
		return err
	}
	copyDefinitions(ctx, cli)

	// Create registries for Sources
	sourceReg := sourceregistry.NewWithBuiltinSources()

	// Get our kube-trigger config.
	conf, err := config.NewFromFileOrDir(opt.Config)
	if err != nil {
		return errors.Wrapf(err, "error when parsing config %s", opt.Config)
	}
	err = conf.Validate(ctx, cli, sourceReg)
	if err != nil {
		return errors.Wrapf(err, "cannot validate config")
	}
	if err = conf.ValidateExpressions(opt.CELExpressions); err != nil {
		return errors.Wrapf(err, "cannot validate config")
	}

	defer utilruntime.HandleCrash()

	if opt.Engine {
		return runEngine(ctx, cli, conf.Triggers)
	}

	// Create an executor for running Action jobs.
	exe, err := executor.New(opt.getExecutorConfig())
	if err != nil {
		return errors.Wrap(err, "error when creating executor")
	}

	newHandler := func(w v1alpha1.TriggerMeta) (eventhandler.EventHandler, error) {
		return eventhandler.NewFromConfig(ctx, cli, w.Action, w.Filter, exe, eventhandler.Options{CELExpressions: opt.CELExpressions})
	}
	instances, err := initSources(conf.Triggers, sourceReg, newHandler)
	if err != nil {
		return err
	}

	runSources(ctx, instances)

	// Let the workers run Actions.
	exe.RunJobs(ctx)
	return nil
}

// configOwner is the engine owner of the triggers in the config file.
var configOwner = engine.Owner{Kind: "Config", Name: "kube-trigger"}

// runEngine runs triggers in an engine until ctx ends. A trigger that cannot
// start is logged, and the rest run.
// copyDefinitions copies the action Definitions in vela-system to
// ActionDefinitions. A failure is logged, not fatal: the copy is a convenience
// the manager also makes, and a ServiceAccount that may not read Definitions or
// write ActionDefinitions still runs the actions it can load.
func copyDefinitions(ctx context.Context, cli crclient.Client) {
	n, err := definition.MigrateAll(ctx, cli)
	if err != nil {
		logrus.Warnf("cannot copy Definitions to ActionDefinitions: %s", err)
	}
	if n > 0 {
		logrus.Infof("copied %d Definitions to ActionDefinitions", n)
	}
}

func runEngine(ctx context.Context, cli crclient.Client, triggers []v1alpha1.TriggerMeta) error {
	clusters, err := k8sresourcewatcher.NewMultiClustersGetter(k8sresourcewatcher.MultiClusterConfigType)
	if err != nil {
		return err
	}
	e, err := engine.New(opt.engineOptions(clusters.GetDynamicClientAndMapper))
	if err != nil {
		return errors.Wrap(err, "error when creating the engine")
	}
	if err := e.Sync(configOwner, engineTriggers(ctx, e, cli, triggers)); err != nil {
		return err
	}
	return e.Start(ctx)
}

// engineTriggers are the triggers e can run, each named as the config names
// it or by its place in the file.
func engineTriggers(ctx context.Context, e *engine.Engine, cli crclient.Client, triggers []v1alpha1.TriggerMeta) []engine.Trigger {
	var out []engine.Trigger
	for i, tm := range triggers {
		name := tm.Name
		if name == "" {
			name = fmt.Sprintf("trigger-%d", i)
		}
		if tm.Suspend {
			logger.Infof("trigger %s is suspended", name)
			continue
		}
		t, err := engineTrigger(ctx, cli, name, tm)
		if err == nil {
			err = e.Validate(t)
		}
		if err != nil {
			logger.Errorf("trigger %s cannot start: %v", name, err)
			continue
		}
		out = append(out, t)
	}
	return out
}

func engineTrigger(ctx context.Context, cli crclient.Client, name string, tm v1alpha1.TriggerMeta) (engine.Trigger, error) {
	a, err := action.NewCUEAction(ctx, cli, tm.Action, opt.CELExpressions)
	if err != nil {
		return engine.Trigger{}, err
	}
	return engine.FromMeta(name, tm, a)
}

// runSources starts every Source. One that fails to start is logged, and the
// rest are still started.
func runSources(ctx context.Context, instances []types.Source) {
	for _, instance := range instances {
		err := instance.Run(ctx)
		if err != nil {
			logger.Errorf("source %s failed to run: %v", instance.Type(), err)
			continue
		}
	}
}

// initSources initializes the Source of every trigger with that trigger's
// event handler, and returns the Sources to run. Triggers of a singleton
// Source type share one instance; every other trigger gets its own.
func initSources(triggers []v1alpha1.TriggerMeta, sourceReg *sourceregistry.Registry, newHandler func(v1alpha1.TriggerMeta) (eventhandler.EventHandler, error)) ([]types.Source, error) {
	var instances []types.Source
	singletons := make(map[string]types.Source)

	for _, w := range triggers {
		// Make this Source type exists.
		s, ok := sourceReg.Get(w.Source.Type)
		if !ok {
			logger.Errorf("source type %s does not exist", w.Source.Type)
			continue
		}

		source, shared := singletons[w.Source.Type]
		if !shared {
			source = s.New()
		}

		// Create a EventHandler
		eh, err := newHandler(w)
		if err != nil {
			return nil, errors.Wrapf(err, "cannot set up trigger for source %s", w.Source.Type)
		}

		// Initialize Source, with user-provided prop and event handler
		err = source.Init(w.Source.Properties, eh)
		if err != nil {
			logger.Errorf("failed to initialize source %s: %s", source.Type(), err)
			continue
		}

		if shared {
			continue
		}
		instances = append(instances, source)
		if s.Singleton() {
			singletons[w.Source.Type] = source
		}
	}
	return instances, nil
}

// Runner manages the task execution.
type Runner struct {
	errChan chan error
	start   func(ctx context.Context) error
	once    sync.Once
}

// NewRunner new a Runner
func NewRunner() *Runner {
	return &Runner{
		errChan: make(chan error),
		start:   run,
	}
}

// Start the task.
func (r *Runner) Start(ctx context.Context) error {
	if enableLeaderElection {
		return r.startLeaderElection(ctx)
	}
	go func() {
		if err := r.start(ctx); err != nil {
			r.errChan <- err
		}
	}()
	return nil
}

func (r *Runner) startLeaderElection(ctx context.Context) error {
	cclient, err := v1.NewForConfig(ctrl.GetConfigOrDie())
	if err != nil {
		return err
	}
	leaderElectionName := fmt.Sprintf("kube-trigger-%s",
		strings.ToLower(strings.ReplaceAll(version.Version, ".", "-")),
	)
	leaderElectionID := fmt.Sprintf("%s-%s", leaderElectionName, uuid.NewUUID())
	lock := &resourcelock.LeaseLock{
		LeaseMeta: metav1.ObjectMeta{
			Name:      leaderElectionName,
			Namespace: "vela-system",
		},
		Client: cclient,
		LockConfig: resourcelock.ResourceLockConfig{
			Identity: leaderElectionID,
		},
	}
	callbacks := leaderelection.LeaderCallbacks{
		OnStartedLeading: func(ctx context.Context) {
			r.once.Do(func() {
				if err = r.start(ctx); err != nil {
					r.errChan <- err
				}
			})
		},
		OnStoppedLeading: func() {
			r.errChan <- errors.New("leader election lost")
		},
	}
	l, err := leaderelection.NewLeaderElector(
		leaderelection.LeaderElectionConfig{
			Lock:          lock,
			LeaseDuration: leaseDuration,
			RenewDeadline: renewDeadline,
			RetryPeriod:   retryPeriod,
			Callbacks:     callbacks,
		})
	if err != nil {
		return err
	}
	go func() {
		l.Run(ctx)
	}()
	return err
}

// Err return the runner's runtime error
func (r *Runner) Err() chan error {
	return r.errChan
}
