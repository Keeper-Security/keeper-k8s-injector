// Package main is the entry point for the Keeper webhook controller.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/keeper-security/keeper-k8s-injector/pkg/customca"
	"github.com/keeper-security/keeper-k8s-injector/pkg/metrics"
	"github.com/keeper-security/keeper-k8s-injector/pkg/webhook"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	ctrlzap "sigs.k8s.io/controller-runtime/pkg/log/zap"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	ctrlwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// Build information, injected at build time via -ldflags (see Makefile / Dockerfiles).
var (
	Version   = "dev"
	GitCommit = "unknown"
	BuildDate = "unknown"
)

var (
	scheme = runtime.NewScheme()
)

func init() {
	_ = corev1.AddToScheme(scheme)
}

func main() {
	var (
		metricsAddr          string
		probeAddr            string
		enableLeaderElection bool
		certDir              string
		sidecarImage         string
		logLevel             string
		logFormat            string
		showVersion          bool
	)

	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metrics endpoint binds to (\"0\" disables it).")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false, "Enable leader election for controller manager.")
	flag.StringVar(&certDir, "cert-dir", "/etc/webhook/certs", "Directory containing TLS certificates.")
	flag.StringVar(&sidecarImage, "sidecar-image", "keeper/injector-sidecar:latest", "Image for the sidecar container.")
	flag.StringVar(&logLevel, "log-level", "info", "Log level (debug, info, warn, error).")
	flag.StringVar(&logFormat, "log-format", "json", "Log format (json, console).")
	flag.BoolVar(&showVersion, "version", false, "Print version information and exit.")
	flag.Parse()

	if showVersion {
		fmt.Printf("keeper-webhook %s (commit %s, built %s)\n", Version, GitCommit, BuildDate)
		os.Exit(0)
	}

	// Set up logger
	logger := setupLogger(logLevel, logFormat)
	ctrl.SetLogger(ctrlzap.New(ctrlzap.UseDevMode(logFormat == "console")))

	logger.Info("starting Keeper webhook controller",
		zap.String("version", Version),
		zap.String("gitCommit", GitCommit),
		zap.String("buildDate", BuildDate),
		zap.String("sidecarImage", sidecarImage),
		zap.String("certDir", certDir))

	// Trust a custom CA for the Keeper calls made at admission (K8s Secret and env-var
	// injection), before anything opens a TLS connection.
	if path := os.Getenv(envCACertFile); path != "" {
		if _, statErr := os.Stat(path); statErr != nil {
			logger.Warn("custom CA certificate not readable", zap.String("path", path), zap.Error(statErr))
		} else if caErr := customca.Trust(logger, path); caErr != nil {
			logger.Warn("failed to load custom CA certificate", zap.Error(caErr))
		}
	}

	// Expose the webhook's own metrics on the manager's metrics endpoint.
	ctrlmetrics.Registry.MustRegister(metrics.WebhookCollectors()...)

	// Create manager
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		HealthProbeBindAddress: probeAddr,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "keeper-injector-leader",
		WebhookServer: ctrlwebhook.NewServer(ctrlwebhook.Options{
			Port:    9443,
			CertDir: certDir,
		}),
	})
	if err != nil {
		logger.Fatal("unable to create manager", zap.Error(err))
	}

	// Configure webhook
	webhookCfg, err := webhookConfigFromEnv(sidecarImage, os.LookupEnv)
	if err != nil {
		logger.Fatal("invalid configuration", zap.Error(err))
	}
	logger.Info("webhook configuration",
		zap.Strings("excludedNamespaces", webhookCfg.ExcludedNamespaces),
		zap.String("defaultRefreshInterval", webhookCfg.DefaultRefreshInterval),
		zap.Bool("defaultFailOnError", webhookCfg.DefaultFailOnError),
		zap.String("defaultKSMConfig", webhookCfg.DefaultAuthSecretName),
		zap.String("sidecarImagePullPolicy", string(webhookCfg.SidecarImagePullPolicy)),
		zap.String("metricsBindAddress", metricsAddr))

	// Create decoder for webhook
	decoder := admission.NewDecoder(scheme)

	// Create and register mutating webhook
	mutator := webhook.NewPodMutator(mgr.GetClient(), logger, webhookCfg)
	if err := mutator.InjectDecoder(decoder); err != nil {
		logger.Fatal("failed to inject decoder", zap.Error(err))
	}
	mgr.GetWebhookServer().Register("/mutate-pods", &ctrlwebhook.Admission{Handler: mutator})

	// Add health checks
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		logger.Fatal("unable to set up health check", zap.Error(err))
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		logger.Fatal("unable to set up ready check", zap.Error(err))
	}

	logger.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		logger.Fatal("problem running manager", zap.Error(err))
	}
}

func setupLogger(level, format string) *zap.Logger {
	var zapLevel zapcore.Level
	switch level {
	case "debug":
		zapLevel = zapcore.DebugLevel
	case "info":
		zapLevel = zapcore.InfoLevel
	case "warn":
		zapLevel = zapcore.WarnLevel
	case "error":
		zapLevel = zapcore.ErrorLevel
	default:
		zapLevel = zapcore.InfoLevel
	}

	var config zap.Config
	if format == "console" {
		config = zap.NewDevelopmentConfig()
	} else {
		config = zap.NewProductionConfig()
	}
	config.Level = zap.NewAtomicLevelAt(zapLevel)

	logger, err := config.Build()
	if err != nil {
		panic(err)
	}
	return logger
}
