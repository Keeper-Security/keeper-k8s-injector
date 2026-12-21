// Package main is the entry point for the Keeper sidecar agent.
package main

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/keeper-security/keeper-k8s-injector/pkg/config"
	"github.com/keeper-security/keeper-k8s-injector/pkg/ksm"
	"github.com/keeper-security/keeper-k8s-injector/pkg/sidecar"
	"github.com/keeper-security/keeper-k8s-injector/pkg/sidecar/cloud"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// secretsConfig is the JSON configuration structure passed via environment
type secretsConfig struct {
	Secrets       []secretEntry `json:"secrets"`
	Folders       []folderEntry `json:"folders,omitempty"`
	FailOnError   bool          `json:"failOnError"`
	StrictLookup  bool          `json:"strictLookup"`
	RefreshSignal string        `json:"refreshSignal"`
	AuthMethod    string        `json:"authMethod,omitempty"` // "secret", "oidc", "aws-secrets-manager", "gcp-secret-manager", "azure-key-vault"

	// Cloud provider configuration
	AWSSecretID     string `json:"awsSecretId,omitempty"`
	AWSRegion       string `json:"awsRegion,omitempty"`
	GCPSecretID     string `json:"gcpSecretId,omitempty"`
	AzureVaultName  string `json:"azureVaultName,omitempty"`
	AzureSecretName string `json:"azureSecretName,omitempty"`

	// K8s Secret rotation (round-tripped from the webhook so the sidecar can refresh K8s Secrets)
	K8sSecretRotation  bool   `json:"k8sSecretRotation,omitempty"`
	K8sSecretNamespace string `json:"k8sSecretNamespace,omitempty"`
	K8sSecretMode      string `json:"k8sSecretMode,omitempty"`
}

type secretEntry struct {
	Name     string   `json:"name"`
	Path     string   `json:"path"`
	Format   string   `json:"format"`
	Template string   `json:"template,omitempty"`
	Fields   []string `json:"fields,omitempty"`
	Notation string   `json:"notation,omitempty"`
	FileName string   `json:"fileName,omitempty"`
	IsFile   bool     `json:"isFile,omitempty"`

	// K8s Secret injection (must round-trip so sidecar rotation can update the Secret)
	InjectAsK8sSecret bool              `json:"injectAsK8sSecret,omitempty"`
	K8sSecretName     string            `json:"k8sSecretName,omitempty"`
	K8sSecretKeys     map[string]string `json:"k8sSecretKeys,omitempty"`
}

type folderEntry struct {
	FolderUID  string `json:"folderUid,omitempty"`
	FolderPath string `json:"folderPath,omitempty"`
	OutputPath string `json:"outputPath"`
}

// Build information, injected at build time via -ldflags (see Makefile / Dockerfiles).
var (
	Version   = "dev"
	GitCommit = "unknown"
	BuildDate = "unknown"
)

func main() {
	var (
		mode            string
		refreshInterval time.Duration
		logLevel        string
		logFormat       string
		showVersion     bool
		healthPort      int
	)

	flag.StringVar(&mode, "mode", "sidecar", "Operating mode: init or sidecar")
	flag.DurationVar(&refreshInterval, "refresh-interval", 5*time.Minute, "Secret refresh interval (sidecar mode only)")
	flag.StringVar(&logLevel, "log-level", "info", "Log level (debug, info, warn, error)")
	flag.StringVar(&logFormat, "log-format", "json", "Log format (json, console)")
	flag.BoolVar(&showVersion, "version", false, "Print version information and exit")
	flag.IntVar(&healthPort, "health-port", sidecar.DefaultHealthPort, "Port for the health and metrics server")
	flag.Parse()

	if showVersion {
		fmt.Printf("keeper-sidecar %s (commit %s, built %s)\n", Version, GitCommit, BuildDate)
		os.Exit(0)
	}

	// Set up logger
	logger := setupLogger(logLevel, logFormat)

	logger.Info("starting Keeper sidecar agent",
		zap.String("version", Version),
		zap.String("gitCommit", GitCommit),
		zap.String("buildDate", BuildDate),
		zap.String("mode", mode),
		zap.Duration("refreshInterval", refreshInterval))

	// Load custom CA certificate if present (for corporate proxies)
	if err := loadCustomCACert(logger); err != nil {
		logger.Warn("failed to load custom CA certificate", zap.Error(err))
	}

	// Parse configuration from environment
	configJSON := os.Getenv("KEEPER_CONFIG")
	if configJSON == "" {
		logger.Fatal("KEEPER_CONFIG environment variable not set")
	}

	var cfg secretsConfig
	if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
		logger.Fatal("failed to parse KEEPER_CONFIG", zap.Error(err))
	}

	// Create context for cloud SDK calls
	ctx := context.Background()

	// Get KSM auth config from cloud provider or K8s Secret
	var ksmConfig string
	var oidcCfg *ksm.OIDCConfig
	var err error

	switch cfg.AuthMethod {
	case "aws-secrets-manager":
		logger.Info("fetching KSM config from AWS Secrets Manager",
			zap.String("secretId", cfg.AWSSecretID),
			zap.String("region", cfg.AWSRegion))

		ksmConfig, err = cloud.FetchKSMConfigFromAWS(ctx, cfg.AWSSecretID, cfg.AWSRegion)
		if err != nil {
			logger.Fatal("failed to fetch KSM config from AWS", zap.Error(err))
		}
		logger.Info("successfully fetched KSM config from AWS Secrets Manager")

	case "gcp-secret-manager":
		logger.Info("fetching KSM config from GCP Secret Manager",
			zap.String("secretId", cfg.GCPSecretID))

		ksmConfig, err = cloud.FetchKSMConfigFromGCP(ctx, cfg.GCPSecretID)
		if err != nil {
			logger.Fatal("failed to fetch KSM config from GCP", zap.Error(err))
		}
		logger.Info("successfully fetched KSM config from GCP Secret Manager")

	case "azure-key-vault":
		logger.Info("fetching KSM config from Azure Key Vault",
			zap.String("vaultName", cfg.AzureVaultName),
			zap.String("secretName", cfg.AzureSecretName))

		ksmConfig, err = cloud.FetchKSMConfigFromAzure(ctx, cfg.AzureVaultName, cfg.AzureSecretName)
		if err != nil {
			logger.Fatal("failed to fetch KSM config from Azure", zap.Error(err))
		}
		logger.Info("successfully fetched KSM config from Azure Key Vault")

	case "secret", "":
		// Default: read from K8s Secret via environment variable
		ksmConfig = os.Getenv("KEEPER_AUTH_CONFIG")
		if ksmConfig == "" {
			logger.Fatal("KEEPER_AUTH_CONFIG environment variable not set")
		}
		logger.Debug("using KSM config from Kubernetes Secret")

	case "oidc":
		// Federated client: the config (authType "oauth") comes from the K8s Secret like
		// secret auth; the pod's projected ServiceAccount token authenticates each request.
		ksmConfig = os.Getenv("KEEPER_AUTH_CONFIG")
		if ksmConfig == "" {
			logger.Fatal("KEEPER_AUTH_CONFIG environment variable not set")
		}
		oidcCfg, err = oidcConfigFromEnv()
		if err != nil {
			logger.Fatal("invalid OIDC configuration", zap.Error(err))
		}
		logger.Info("using federated (OIDC) authentication with the projected ServiceAccount token",
			zap.String("tokenFile", oidcCfg.TokenPath),
			zap.String("audience", oidcCfg.Audience),
			zap.String("expectedSubject", oidcCfg.Subject))

	default:
		logger.Fatal("unknown auth method",
			zap.String("authMethod", cfg.AuthMethod),
			zap.Strings("supported", []string{"secret", "oidc", "aws-secrets-manager", "gcp-secret-manager", "azure-key-vault"}))
	}

	// Validate KSM config format before use
	if err := validateKSMConfig(ksmConfig); err != nil {
		logger.Fatal("invalid KSM configuration", zap.Error(err))
	}
	logger.Debug("KSM configuration validated successfully")

	// Convert to agent config
	secrets := make([]sidecar.SecretConfig, len(cfg.Secrets))
	for i, s := range cfg.Secrets {
		secrets[i] = sidecar.SecretConfig{
			Name:              s.Name,
			Path:              s.Path,
			Format:            s.Format,
			Template:          s.Template,
			Fields:            s.Fields,
			Notation:          s.Notation,
			FileName:          s.FileName,
			IsFile:            s.IsFile,
			InjectAsK8sSecret: s.InjectAsK8sSecret,
			K8sSecretName:     s.K8sSecretName,
			K8sSecretKeys:     s.K8sSecretKeys,
		}
	}

	// Convert folders
	folders := make([]sidecar.FolderConfig, len(cfg.Folders))
	for i, f := range cfg.Folders {
		folders[i] = sidecar.FolderConfig{
			FolderUID:  f.FolderUID,
			FolderPath: f.FolderPath,
			OutputPath: f.OutputPath,
		}
	}

	agentMode := sidecar.ModeSidecar
	if mode == "init" {
		agentMode = sidecar.ModeInit
	}

	agentCfg := &sidecar.AgentConfig{
		Mode:            agentMode,
		Secrets:         secrets,
		Folders:         folders,
		RefreshInterval: refreshInterval,
		FailOnError:     cfg.FailOnError,
		StrictLookup:    cfg.StrictLookup,
		RefreshSignal:   cfg.RefreshSignal,
		KSMConfig:       ksmConfig,
		AuthMethod:      cfg.AuthMethod,
		OIDC:            oidcCfg,
		HealthPort:      healthPort,
		Logger:          logger,

		K8sSecretRotation:  cfg.K8sSecretRotation,
		K8sSecretNamespace: cfg.K8sSecretNamespace,
		K8sSecretMode:      cfg.K8sSecretMode,
	}

	// Create and run agent
	agent, err := sidecar.NewAgent(agentCfg)
	if err != nil {
		logger.Fatal("failed to create agent", zap.Error(err))
	}

	if err := agent.Run(ctx); err != nil {
		logger.Fatal("agent failed", zap.Error(err))
	}

	logger.Info("agent completed successfully")
}

// oidcConfigFromEnv reads the federated (OIDC) settings the webhook sets on the init and
// sidecar containers. Only the token file is required; the audience and ServiceAccount name
// make warnings and rejection advice concrete.
func oidcConfigFromEnv() (*ksm.OIDCConfig, error) {
	tokenPath := strings.TrimSpace(os.Getenv(config.EnvOIDCTokenFile))
	if tokenPath == "" {
		return nil, fmt.Errorf("%s is not set: it must name the projected ServiceAccount token file (the webhook sets it to %s)", config.EnvOIDCTokenFile, config.OIDCTokenFile)
	}
	oidcCfg := &ksm.OIDCConfig{
		TokenPath: tokenPath,
		Audience:  strings.TrimSpace(os.Getenv(config.EnvOIDCAudience)),
	}
	namespace := strings.TrimSpace(os.Getenv("POD_NAMESPACE"))
	serviceAccount := strings.TrimSpace(os.Getenv(config.EnvPodServiceAccount))
	if namespace != "" && serviceAccount != "" {
		oidcCfg.Subject = "system:serviceaccount:" + namespace + ":" + serviceAccount
	}
	return oidcCfg, nil
}

// customCACertPath is where the webhook mounts the CA from keeper.security/ca-cert-secret or
// keeper.security/ca-cert-configmap.
const customCACertPath = "/usr/local/share/ca-certificates/keeper-ca.crt"

// defaultLinuxCertDirs are the directories Go reads system certificates from on Linux. Setting
// SSL_CERT_DIR replaces this list, so they are kept alongside the custom CA's directory.
var defaultLinuxCertDirs = []string{"/etc/ssl/certs", "/etc/pki/tls/certs"}

// loadCustomCACert trusts the custom CA for corporate proxies and SSL inspection (Zscaler,
// Palo Alto, Cisco Umbrella, ...), if one is mounted.
func loadCustomCACert(logger *zap.Logger) error {
	return trustCustomCA(logger, customCACertPath)
}

// trustCustomCA adds the CA certificate at path to the process's system root pool, so every
// TLS client that relies on the system roots trusts it. That includes clients that build their
// own http.Transport, as the KSM Go SDK does since 1.7.0, which is why replacing
// http.DefaultTransport is not enough. Go loads the system roots once, on first use, from the
// default bundle plus SSL_CERT_DIR, so this must run before anything makes a TLS connection.
// A missing file is not an error: no custom CA is configured.
func trustCustomCA(logger *zap.Logger, path string) error {
	certPEM, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read custom CA certificate %s: %w", path, err)
	}
	if !x509.NewCertPool().AppendCertsFromPEM(certPEM) {
		return fmt.Errorf("custom CA certificate %s contains no PEM certificates", path)
	}

	logger.Info("loading custom CA certificate", zap.String("path", path))

	dirs := []string{filepath.Dir(path)}
	if existing := os.Getenv("SSL_CERT_DIR"); existing != "" {
		dirs = append(dirs, existing)
	} else {
		dirs = append(dirs, defaultLinuxCertDirs...)
	}
	if err := os.Setenv("SSL_CERT_DIR", strings.Join(dirs, ":")); err != nil {
		return fmt.Errorf("set SSL_CERT_DIR: %w", err)
	}
	if _, err := x509.SystemCertPool(); err != nil {
		return fmt.Errorf("load system certificate pool: %w", err)
	}

	logger.Info("custom CA certificate loaded successfully")
	return nil
}

// validateKSMConfig validates the KSM configuration format.
// Accepts either base64-encoded or plain JSON config.
// Returns error if config is invalid or missing required fields.
func validateKSMConfig(config string) error {
	if config == "" {
		return fmt.Errorf("KSM config is empty")
	}

	trimmed := strings.TrimSpace(config)

	// Try to parse as JSON first
	var test map[string]interface{}
	if err := json.Unmarshal([]byte(trimmed), &test); err == nil {
		// Valid JSON - check for required fields
		if _, ok := test["clientId"]; !ok {
			return fmt.Errorf("KSM config missing clientId field")
		}
		return nil
	}

	// Not JSON - should be base64
	decoded, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		return fmt.Errorf("KSM config is neither valid JSON nor base64: %w", err)
	}

	// Parse decoded as JSON
	if err := json.Unmarshal(decoded, &test); err != nil {
		return fmt.Errorf("decoded KSM config is not valid JSON: %w", err)
	}

	// Check for required fields
	if _, ok := test["clientId"]; !ok {
		return fmt.Errorf("KSM config missing clientId field")
	}

	return nil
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
