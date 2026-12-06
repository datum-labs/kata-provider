// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	// Import every Kubernetes client authentication plugin, for example Azure,
	// GCP, and OIDC, so that exec-entrypoint and run can use them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	computev1alpha "go.datum.net/compute/api/v1alpha"
	"go.miloapis.com/billing/emission"
	prometheusexporter "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"go.datum.net/kata-provider/internal/config"
	"go.datum.net/kata-provider/internal/controller"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
	codecs   = serializer.NewCodecFactory(scheme, serializer.EnableStrict)
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(computev1alpha.AddToScheme(scheme))

	utilruntime.Must(config.AddToScheme(scheme))
	utilruntime.Must(config.RegisterDefaults(scheme))

	// +kubebuilder:scaffold:scheme
}

func main() {
	var enableLeaderElection bool
	var leaderElectionNamespace string
	var probeAddr string
	var serverConfigFile string

	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.StringVar(&leaderElectionNamespace, "leader-elect-namespace", "", "The namespace to use for leader election.")
	flag.StringVar(&serverConfigFile, "server-config", "", "path to the server config file")

	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)

	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	var serverConfig config.KataProvider
	if len(serverConfigFile) > 0 {
		configData, err := os.ReadFile(serverConfigFile)
		if err != nil {
			setupLog.Error(fmt.Errorf("unable to read server config from %q", serverConfigFile), "")
			os.Exit(1)
		}
		if err := runtime.DecodeInto(codecs.UniversalDecoder(), configData, &serverConfig); err != nil {
			setupLog.Error(err, "unable to decode server config")
			os.Exit(1)
		}
	} else {
		// Decoding a configuration file applies the declared defaults. A
		// deployment that supplies no file still needs those defaults, so apply
		// them directly.
		scheme.Default(&serverConfig)
	}

	if err := serverConfig.DownstreamResourceManagement.Validate(); err != nil {
		setupLog.Error(err, "invalid server config")
		os.Exit(1)
	}

	setupLog.Info("server config", "config", serverConfig)

	cpuRequestPercent, cpuErr := requestPercentFromEnv("CPU_REQUEST_PERCENT")
	memoryRequestPercent, memoryErr := requestPercentFromEnv("MEMORY_REQUEST_PERCENT")
	if err := errors.Join(cpuErr, memoryErr); err != nil {
		setupLog.Error(err, "invalid overcommit setting")
		os.Exit(1)
	}

	cfg := ctrl.GetConfigOrDie()
	ctx := ctrl.SetupSignalHandler()

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme,
		// The cache is scoped to the runtime class that this provider serves.
		// The scope is a correctness and memory-safety requirement, not an
		// optimization. For the reasoning, see controller.CacheOptions.
		Cache:                         controller.CacheOptions(serverConfig.DownstreamResourceManagement.NodeSelector),
		Metrics:                       serverConfig.MetricsServer.Options(ctx, nil),
		WebhookServer:                 webhook.NewServer(serverConfig.WebhookServer.Options(ctx, nil)),
		HealthProbeBindAddress:        probeAddr,
		LeaderElection:                enableLeaderElection,
		LeaderElectionID:              "b9c2e4a7.datumapis.com",
		LeaderElectionNamespace:       leaderElectionNamespace,
		LeaderElectionConfig:          leaderElectionRestConfig(cfg),
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if err = (&controller.InstanceReconciler{
		Config:               &serverConfig,
		CPURequestPercent:    cpuRequestPercent,
		MemoryRequestPercent: memoryRequestPercent,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "InstanceReconciler")
		os.Exit(1)
	}

	if err = (&controller.NodeMemoryReconciler{Config: &serverConfig}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "NodeMemoryReconciler")
		os.Exit(1)
	}

	promExporter, err := prometheusexporter.New(
		prometheusexporter.WithRegisterer(ctrlmetrics.Registry),
	)
	if err != nil {
		setupLog.Error(err, "unable to create prometheus exporter for usage metrics")
		os.Exit(1)
	}
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(promExporter))
	defer func() {
		_ = meterProvider.Shutdown(ctx)
	}()

	recorderOpts := []emission.Option{
		emission.WithMeterProvider(meterProvider),
	}
	if serverConfig.UsageMetering.Endpoint != "" {
		recorderOpts = append(recorderOpts, emission.WithEndpoint(serverConfig.UsageMetering.Endpoint))
	}
	usageRecorder, err := emission.NewUsageRecorder(recorderOpts...)
	if err != nil {
		setupLog.Error(err, "unable to create usage recorder")
		os.Exit(1)
	}

	if err = (&controller.UsageReconciler{
		Recorder:         usageRecorder,
		FlushInterval:    serverConfig.UsageMetering.FlushInterval.Duration,
		MaxBackfill:      serverConfig.UsageMetering.MaxBackfill.Duration,
		TerminationGrace: serverConfig.UsageMetering.TerminationGrace.Duration,
		EmitGiveUp:       serverConfig.UsageMetering.EmitGiveUp.Duration,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "UsageReconciler")
		os.Exit(1)
	}

	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager",
		"runtimeClass", controller.RuntimeClassName,
		"runtimeHandler", serverConfig.DownstreamResourceManagement.RuntimeHandler,
		"cpuRequestPercent", cpuRequestPercent,
		"memoryRequestPercent", memoryRequestPercent,
	)
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

const (
	leaderElectionQPS   = 5
	leaderElectionBurst = 10
)

// requestPercentFromEnv returns the percentage in the named environment
// variable, or 100 if it is unset.
func requestPercentFromEnv(name string) (int, error) {
	value := os.Getenv(name)
	if value == "" {
		return 100, nil
	}
	percent, err := strconv.Atoi(value)
	if err != nil || percent < 1 || percent > 100 {
		return 0, fmt.Errorf("%s=%q: want an integer from 1 to 100", name, value)
	}
	return percent, nil
}

func leaderElectionRestConfig(base *rest.Config) *rest.Config {
	cfg := rest.CopyConfig(base)
	cfg.RateLimiter = nil
	cfg.QPS = leaderElectionQPS
	cfg.Burst = leaderElectionBurst
	cfg.Dial = (&net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext
	return cfg
}
