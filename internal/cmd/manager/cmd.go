/*
Copyright 2020 Opstree Solutions.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package manager

import (
	"flag"
	"time"

	rvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redis/v1beta2"
	rcvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/rediscluster/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	rsvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redissentinel/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/operator"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/redis"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/scheme"
	rediscontroller "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/redis"
	redisbackupcontroller "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/redisbackup"
	redisclustercontroller "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/rediscluster"
	redisreplicationcontroller "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/redisreplication"
	redisrestorecontroller "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/redisrestore"
	redissentinelcontroller "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/redissentinel"
	intctrlutil "github.com/OT-CONTAINER-KIT/redis-operator/internal/controllerutil"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/envs"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/features"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/monitoring"
	coreWebhook "github.com/OT-CONTAINER-KIT/redis-operator/internal/webhook"
	rediscli "github.com/redis/go-redis/v9"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsfilters "sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

var setupLog = ctrl.Log.WithName("setup")

// managerOptions contains all options needed for the manager
type managerOptions struct {
	metricsAddr             string
	secureMetrics           bool
	probeAddr               string
	pprofAddr               string
	enableLeaderElection    bool
	enableWebhooks          bool
	maxConcurrentReconciles int
	featureGatesString      string
	zapOptions              zap.Options
}

// CMD creates a cobra command for running the Redis operator manager
func CMD() *cobra.Command {
	opts := &managerOptions{
		zapOptions: zap.Options{
			Development: false,
		},
	}

	cmd := &cobra.Command{
		Use:   "manager",
		Short: "Start the Redis operator manager",
		PreRunE: func(cmd *cobra.Command, args []string) error {
			// Bind all flags to viper
			return viper.BindPFlags(cmd.Flags())
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runManager(opts)
		},
	}

	addFlags(cmd, opts)

	return cmd
}

// addFlags adds command line flags
func addFlags(cmd *cobra.Command, opts *managerOptions) {
	cmd.Flags().StringVar(&opts.metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	cmd.Flags().BoolVar(&opts.secureMetrics, "metrics-secure", false, "If set, the metrics endpoint is served securely over HTTPS with authentication and authorization. Defaults to false (plain HTTP).")
	cmd.Flags().StringVar(&opts.probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	cmd.Flags().StringVar(&opts.pprofAddr, "pprof-bind-address", "", "The address the pprof endpoint binds to. If empty, pprof is disabled. Example: ':6060'")
	cmd.Flags().BoolVar(&opts.enableLeaderElection, "leader-elect", false, "Enable leader election for controller manager. Enabling this will ensure there is only one active controller manager.")
	cmd.Flags().BoolVar(&opts.enableWebhooks, "enable-webhooks", envs.IsWebhookEnabled(), "Enable webhooks")
	cmd.Flags().IntVar(&opts.maxConcurrentReconciles, "max-concurrent-reconciles", 3, "Maximum number of concurrent reconciles per controller. Reconciles for distinct objects run in parallel (controller-runtime still serializes per object), so a single slow or stuck reconcile cannot starve other Redis resources across namespaces.")
	cmd.Flags().StringVar(&opts.featureGatesString, "feature-gates", envs.GetFeatureGates(), "A set of key=value pairs that describe feature gates for alpha/experimental features. "+
		"Options are:\n  GenerateConfigInInitContainer=true|false: enables using init container for config generation"+
		"\n  AvoidCommandLinePassword=true|false: prevents using -a <password> in redis-cli commands")
	cmd.Flags().Duration(
		operator.KubeClientTimeoutMGRFlag,
		60*time.Second,
		"Timeout for requests made by the Kubernetes API client.",
	)
	cmd.Flags().Float32(
		operator.KubeClientQPSMGRFlag,
		0,
		"Maximum number of queries per second to the Kubernetes API.",
	)
	zapFlagSet := flag.NewFlagSet("zap", flag.ExitOnError)
	opts.zapOptions.BindFlags(zapFlagSet)
	zapFlagSet.VisitAll(func(f *flag.Flag) {
		cmd.Flags().AddGoFlag(f)
	})
}

// runManager executes the main logic of the manager
func runManager(opts *managerOptions) error {
	logger := zap.New(zap.UseFlagOptions(&opts.zapOptions))
	ctrl.SetLogger(logger)
	rediscli.SetLogger(newGoRedisLogger(logger.WithName("go-redis")))

	monitoring.RegisterRedisReplicationMetrics()
	monitoring.RegisterRedisClusterMetrics()

	setupLog.Info("setting up v1beta2 scheme")
	scheme.SetupV1beta2Scheme()

	setupLog.Info("setting up v1alpha1 scheme")
	scheme.SetupV1alpha1Scheme()

	if err := setupFeatureGates(opts.featureGatesString); err != nil {
		return err
	}

	// Config to talk to k8s api server
	cfg := ctrl.GetConfigOrDie()

	configuredQPS := float32(viper.GetFloat64(operator.KubeClientQPSMGRFlag))
	if configuredQPS > 0 {
		cfg.QPS = configuredQPS
		cfg.Burst = int(configuredQPS * 2)
	}
	cfg.Timeout = viper.GetDuration(operator.KubeClientTimeoutMGRFlag)

	ctrlOptions := createControllerOptions(opts)
	mgr, err := ctrl.NewManager(cfg, ctrlOptions)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		return err
	}
	k8sClient, err := createK8sClient(configuredQPS)
	if err != nil {
		return err
	}
	if err := setupControllers(mgr, k8sClient, cfg, opts.maxConcurrentReconciles); err != nil {
		return err
	}
	if opts.enableWebhooks {
		if err := setupWebhooks(mgr); err != nil {
			return err
		}
	}
	if err := setupHealthChecks(mgr); err != nil {
		return err
	}
	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		return err
	}
	return nil
}

// setupFeatureGates sets up feature gates
func setupFeatureGates(featureGatesString string) error {
	if len(featureGatesString) > 0 {
		if err := features.MutableFeatureGate.Set(featureGatesString); err != nil {
			setupLog.Error(err, "unable to set feature gates")
			return err
		}
	}
	return nil
}

// createControllerOptions creates configuration options for the manager
func createControllerOptions(opts *managerOptions) ctrl.Options {
	metricsOptions := metricsserver.Options{
		BindAddress: opts.metricsAddr,
	}
	if opts.secureMetrics {
		metricsOptions.SecureServing = true
		metricsOptions.FilterProvider = metricsfilters.WithAuthenticationAndAuthorization
	}

	options := ctrl.Options{
		Metrics: metricsOptions,
		WebhookServer: &webhook.DefaultServer{
			Options: webhook.Options{
				Port: 9443,
			},
		},
		HealthProbeBindAddress: opts.probeAddr,
		LeaderElection:         opts.enableLeaderElection,
		LeaderElectionID:       "6cab913b.redis.opstreelabs.in",
	}

	if opts.pprofAddr != "" {
		options.PprofBindAddress = opts.pprofAddr
	}

	watchNamespaces := envs.GetWatchNamespaces()
	if len(watchNamespaces) > 0 {
		options.Cache.DefaultNamespaces = map[string]cache.Config{}
		for _, ns := range watchNamespaces {
			options.Cache.DefaultNamespaces[ns] = cache.Config{}
		}
	}

	return options
}

// createK8sClient creates Kubernetes client
func createK8sClient(qps float32) (kubernetes.Interface, error) {
	k8sConfig := k8sutils.GenerateK8sConfig()

	k8sClient, err := k8sutils.GenerateK8sClient(k8sConfig, qps)
	if err != nil {
		setupLog.Error(err, "unable to create k8s client")
		return nil, err
	}

	return k8sClient, nil
}

// setupControllers sets up all controllers
func setupControllers(mgr ctrl.Manager, k8sClient kubernetes.Interface, restConfig *rest.Config, maxConcurrentReconciles int) error {
	// Get max concurrent reconciles from environment
	maxConcurrentReconciles = envs.GetMaxConcurrentReconciles(maxConcurrentReconciles)

	healer := redis.NewHealer(k8sClient)

	if err := (&rediscontroller.Reconciler{
		Client:      mgr.GetClient(),
		K8sClient:   k8sClient,
		StatefulSet: k8sutils.NewStatefulSetService(k8sClient),
	}).SetupWithManager(mgr, controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles}); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Redis")
		return err
	}
	if err := (&redisclustercontroller.Reconciler{
		Client:      mgr.GetClient(),
		K8sClient:   k8sClient,
		Healer:      healer,
		Checker:     redis.NewChecker(k8sClient),
		Recorder:    mgr.GetEventRecorderFor("rediscluster-controller"),
		StatefulSet: k8sutils.NewStatefulSetService(k8sClient),
	}).SetupWithManager(mgr, controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles}); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "RedisCluster")
		return err
	}
	if err := (&redisreplicationcontroller.Reconciler{
		Client:      mgr.GetClient(),
		K8sClient:   k8sClient,
		Healer:      healer,
		Checker:     redis.NewChecker(k8sClient),
		StatefulSet: k8sutils.NewStatefulSetService(k8sClient),
	}).SetupWithManager(mgr, controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles}); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "RedisReplication")
		return err
	}
	if err := (&redissentinelcontroller.RedisSentinelReconciler{
		Client:             mgr.GetClient(),
		Checker:            redis.NewChecker(k8sClient),
		Healer:             healer,
		K8sClient:          k8sClient,
		ReplicationWatcher: intctrlutil.NewResourceWatcher(),
	}).SetupWithManager(mgr, controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles}); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "RedisSentinel")
		return err
	}
	return setupBackupControllers(mgr, k8sClient, restConfig, controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles})
}

// setupBackupControllers sets up the RedisBackup and RedisRestore controllers
func setupBackupControllers(mgr ctrl.Manager, k8sClient kubernetes.Interface, restConfig *rest.Config, opts controller.Options) error {
	if err := (&redisbackupcontroller.Reconciler{
		Client:     mgr.GetClient(),
		K8sClient:  k8sClient,
		RESTConfig: restConfig,
	}).SetupWithManager(mgr, opts); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "RedisBackup")
		return err
	}
	if err := (&redisrestorecontroller.Reconciler{
		Client:     mgr.GetClient(),
		K8sClient:  k8sClient,
		RESTConfig: restConfig,
	}).SetupWithManager(mgr, opts); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "RedisRestore")
		return err
	}
	return nil
}

// setupWebhooks sets up all webhooks
func setupWebhooks(mgr ctrl.Manager) error {
	if err := (&rvb2.Redis{}).SetupWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "Redis")
		return err
	}
	if err := (&rcvb2.RedisCluster{}).SetupWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "RedisCluster")
		return err
	}
	if err := (&rrvb2.RedisReplication{}).SetupWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "RedisReplication")
		return err
	}
	if err := (&rsvb2.RedisSentinel{}).SetupWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "RedisSentinel")
		return err
	}

	wblog := ctrl.Log.WithName("webhook").WithName("PodAffiniytMutate")
	mgr.GetWebhookServer().Register("/mutate-core-v1-pod", &webhook.Admission{
		Handler: coreWebhook.NewPodAffiniytMutate(mgr.GetClient(), admission.NewDecoder(scheme.Scheme), wblog),
	})

	return nil
}

// setupHealthChecks sets up health and readiness checks
func setupHealthChecks(mgr ctrl.Manager) error {
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		return err
	}

	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		return err
	}

	return nil
}
