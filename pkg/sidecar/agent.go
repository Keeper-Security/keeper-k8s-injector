// Package sidecar implements the secrets agent that runs as init container or sidecar.
package sidecar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/keeper-security/keeper-k8s-injector/pkg/ksm"
	"github.com/keeper-security/keeper-k8s-injector/pkg/metrics"
	"github.com/keeper-security/keeper-k8s-injector/pkg/sidecar/cache"
	"github.com/keeper-security/keeper-k8s-injector/pkg/sidecar/retry"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// Mode represents the agent operating mode
type Mode string

const (
	ModeInit    Mode = "init"
	ModeSidecar Mode = "sidecar"
)

// SecretConfig represents a single secret to fetch
type SecretConfig struct {
	Name     string   `json:"name"`
	Path     string   `json:"path"`
	Format   string   `json:"format"`
	Template string   `json:"template,omitempty"` // Go template string for custom formatting
	Fields   []string `json:"fields,omitempty"`
	Notation string   `json:"notation,omitempty"` // Keeper notation (e.g., keeper://UID/field/password)
	FileName string   `json:"fileName,omitempty"` // For file attachments
	IsFile   bool     `json:"isFile,omitempty"`   // Whether this is a file attachment

	// K8s Secret injection (v0.9.0)
	InjectAsK8sSecret bool              `json:"injectAsK8sSecret,omitempty"` // Enable K8s Secret injection
	K8sSecretName     string            `json:"k8sSecretName,omitempty"`     // K8s Secret name
	K8sSecretKeys     map[string]string `json:"k8sSecretKeys,omitempty"`     // Keeper field → Secret key mapping
}

// errSecretDegraded marks a secret that could not be fetched but was tolerated because
// fail-on-error is false. It is NOT a hard failure, but the secret was not written.
var errSecretDegraded = errors.New("secret unavailable, continuing in degraded mode")

// cacheKey uniquely identifies a secret entry's cached bytes. Keyed by output path (unique
// per entry) rather than record Name, so multiple entries referencing the SAME record with
// different formats/templates/paths don't clobber each other's cache — which would otherwise
// restore the wrong rendering to a path on the Keeper-unavailable fallback.
func (c SecretConfig) cacheKey() string {
	if c.Path != "" {
		return c.Path
	}
	return c.Name
}

// FolderConfig represents a folder to fetch all secrets from
type FolderConfig struct {
	FolderUID  string `json:"folderUid,omitempty"`
	FolderPath string `json:"folderPath,omitempty"`
	OutputPath string `json:"outputPath"`
}

// AgentConfig holds the agent configuration
// DefaultHealthPort is the sidecar health/metrics port when none is configured.
const DefaultHealthPort = 8080

type AgentConfig struct {
	Mode            Mode
	Secrets         []SecretConfig
	Folders         []FolderConfig
	RefreshInterval time.Duration
	FailOnError     bool
	StrictLookup    bool
	RefreshSignal   string
	KSMConfig       string          // Base64-encoded KSM config (for secret auth; the federated config for oidc)
	AuthMethod      string          // Auth method: "secret" (default) or "oidc"
	OIDC            *ksm.OIDCConfig // Token file and advice settings (for oidc)
	HealthPort      int             // Health/metrics server port (0 = 8080)
	Logger          *zap.Logger

	// K8s Secret rotation (v0.9.0)
	K8sSecretRotation  bool   // Enable K8s Secret updates during rotation
	K8sSecretNamespace string // Namespace for K8s Secrets (defaults to pod namespace)
	K8sSecretMode      string // Same conflict mode the webhook used at creation (overwrite|merge|...)
}

// Agent manages secret fetching and rotation
type Agent struct {
	config      *AgentConfig
	ksmClient   *ksm.Client
	k8sClient   kubernetes.Interface // For K8s Secret updates (v0.9.0)
	logger      *zap.Logger
	secretCache *cache.SecretCache
	mu          sync.RWMutex
	lastFetch   map[string]time.Time

	consecutiveBadCycles int         // guarded by mu (only touched inside fetchAllSecrets)
	healthy              atomic.Bool // liveness: false after sustained fetch failures
	ready                atomic.Bool // readiness: true once the initial fetch completes
}

// NewAgent creates a new secrets agent
func NewAgent(cfg *AgentConfig) (*Agent, error) {
	if cfg.Logger == nil {
		cfg.Logger = zap.NewNop()
	}

	// Initialize K8s client if rotation enabled (v0.9.0)
	var k8sClient kubernetes.Interface
	if cfg.K8sSecretRotation {
		config, err := rest.InClusterConfig()
		if err != nil {
			return nil, fmt.Errorf("failed to get in-cluster config: %w", err)
		}
		k8sClient, err = kubernetes.NewForConfig(config)
		if err != nil {
			return nil, fmt.Errorf("failed to create k8s client: %w", err)
		}
		cfg.Logger.Info("K8s Secret rotation enabled", zap.String("namespace", cfg.K8sSecretNamespace))
	}

	a := &Agent{
		config:      cfg,
		k8sClient:   k8sClient,
		logger:      cfg.Logger,
		secretCache: cache.NewSecretCache(24 * time.Hour),
		lastFetch:   make(map[string]time.Time),
	}
	a.healthy.Store(true)
	a.ready.Store(false)
	return a, nil
}

// Run starts the agent in the configured mode
func (a *Agent) Run(ctx context.Context) error {
	// Determine auth method
	authMethod := ksm.AuthMethodSecret
	if a.config.AuthMethod == "oidc" {
		authMethod = ksm.AuthMethodOIDC
	}

	// Initialize KSM client
	ksmCfg := ksm.Config{
		ConfigJSON:  a.config.KSMConfig,
		AuthMethod:  authMethod,
		StrictMatch: a.config.StrictLookup,
		Logger:      a.logger,
	}
	if authMethod == ksm.AuthMethodOIDC {
		ksmCfg.OIDCConfig = a.config.OIDC
	}

	client, err := ksm.NewClient(ctx, ksmCfg)
	if err != nil {
		return fmt.Errorf("failed to create KSM client: %w", err)
	}
	a.ksmClient = client
	defer func() {
		_ = client.Close() // Ignore close errors in defer
	}()

	// Initial fetch
	if err := a.fetchAllSecrets(ctx); err != nil {
		if a.config.FailOnError {
			return fmt.Errorf("initial secret fetch failed: %w", err)
		}
		a.logger.Error("initial secret fetch failed, continuing anyway", zap.Error(err))
	}
	a.ready.Store(true)

	// If init mode, we're done. (fetchAllSecrets already logged the accurate
	// written/degraded/failed counts for this cycle.)
	if a.config.Mode == ModeInit {
		a.logger.Info("init mode complete")
		return nil
	}

	// Sidecar mode: start health server and refresh loop
	return a.runSidecarMode(ctx)
}

// runSidecarMode runs the continuous refresh loop
func (a *Agent) runSidecarMode(ctx context.Context) error {
	// Start health server
	go a.startHealthServer()

	// Set up signal handling
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGTERM, syscall.SIGINT)

	// Refresh ticker
	ticker := time.NewTicker(a.config.RefreshInterval)
	defer ticker.Stop()

	a.logger.Info("starting sidecar mode",
		zap.Duration("refreshInterval", a.config.RefreshInterval))

	for {
		select {
		case <-ctx.Done():
			a.logger.Info("context cancelled, shutting down")
			return nil

		case sig := <-sigChan:
			a.logger.Info("received signal, shutting down", zap.String("signal", sig.String()))
			return nil

		case <-ticker.C:
			if err := a.fetchAllSecrets(ctx); err != nil {
				a.logger.Error("secret refresh failed", zap.Error(err))
				// Don't mark unhealthy on refresh failure - keep last good values
			} else {
				a.logger.Debug("secrets refreshed successfully")
			}

			// Update K8s Secrets if rotation enabled (v0.9.0)
			if err := a.updateK8sSecrets(ctx); err != nil {
				a.logger.Error("K8s secret update failed", zap.Error(err))
			}
		}
	}
}

// fetchAllSecrets fetches all configured secrets and folders
func (a *Agent) fetchAllSecrets(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	var errs []error
	written := 0  // secrets/files actually written this cycle
	degraded := 0 // tolerated failures (fail-on-error=false): nothing written

	// Fetch individual secrets
	for _, secretCfg := range a.config.Secrets {
		startTime := time.Now()
		err := a.fetchSecret(ctx, secretCfg)
		switch {
		case err == nil:
			a.lastFetch[secretCfg.cacheKey()] = time.Now()
			metrics.RecordSecretFetch(secretCfg.Name, true, time.Since(startTime).Seconds())
			written++
		case errors.Is(err, errSecretDegraded):
			// Already logged in fetchSecret; tolerated, but not written.
			degraded++
			metrics.RecordSecretFetch(secretCfg.Name, false, time.Since(startTime).Seconds())
		default:
			a.logger.Error("failed to fetch secret",
				zap.String("name", secretCfg.Name),
				zap.Error(err))
			errs = append(errs, err)
			metrics.RecordSecretFetch(secretCfg.Name, false, time.Since(startTime).Seconds())
		}
	}

	// Fetch secrets from folders
	for _, folderCfg := range a.config.Folders {
		startTime := time.Now()
		count, err := a.fetchSecretsFromFolder(ctx, folderCfg)
		if err != nil {
			a.ksmClient.LogOIDCRejection(err)
			a.logger.Error("failed to fetch secrets from folder",
				zap.String("folder", folderLabel(folderCfg)),
				zap.Error(err))
			errs = append(errs, err)
			metrics.RecordSecretFetch("folder:"+folderLabel(folderCfg), false, time.Since(startTime).Seconds())
		} else {
			a.lastFetch["folder:"+folderLabel(folderCfg)] = time.Now()
			metrics.RecordSecretFetch("folder:"+folderLabel(folderCfg), true, time.Since(startTime).Seconds())
			written += count
		}
	}

	// Update metrics
	metrics.SecretsActive.Set(float64(written))
	if len(errs) == 0 && degraded == 0 {
		metrics.LastRefreshTimestamp.SetToCurrentTime()
		metrics.RecordRefreshCycle(true)
	} else {
		metrics.RecordRefreshCycle(false)
	}

	// Health: flip unhealthy only after several consecutive imperfect cycles, so a transient
	// blip doesn't restart the pod but a sustained outage is observable on /healthz.
	if len(errs) == 0 && degraded == 0 {
		a.consecutiveBadCycles = 0
	} else {
		a.consecutiveBadCycles++
	}
	a.healthy.Store(a.consecutiveBadCycles < 3)

	a.logger.Info("secret fetch cycle complete",
		zap.Int("written", written),
		zap.Int("degraded", degraded),
		zap.Int("failed", len(errs)))

	if len(errs) > 0 && a.config.FailOnError {
		return fmt.Errorf("failed to fetch %d secrets", len(errs))
	}

	return nil
}

// folderLabel identifies a folder for logs/metrics by UID, falling back to path when the
// folder was referenced by path (UID unset) so the label is never empty.
func folderLabel(cfg FolderConfig) string {
	if cfg.FolderUID != "" {
		return cfg.FolderUID
	}
	return cfg.FolderPath
}

// fetchSecret fetches a single secret with retry and caching.
// If Keeper API fails after retries, falls back to cached value (if available).
func (a *Agent) fetchSecret(ctx context.Context, cfg SecretConfig) error {
	a.logger.Debug("fetching secret",
		zap.String("name", cfg.Name),
		zap.String("path", cfg.Path),
		zap.String("notation", cfg.Notation),
		zap.Bool("isFile", cfg.IsFile))

	// One fetch attempt; retried below
	var data []byte
	fetch := func() error {
		var fetchErr error

		// Handle different fetch modes
		switch {
		case cfg.Notation != "":
			data, fetchErr = a.ksmClient.GetNotation(ctx, cfg.Notation)
			if fetchErr != nil {
				// GetNotation already attaches "notation query failed:" context; return as-is
				// to avoid a doubly-wrapped "notation query failed: notation query failed:".
				return fetchErr
			}

		case cfg.IsFile:
			data, fetchErr = a.ksmClient.GetFileContent(ctx, cfg.Name, cfg.FileName)
			if fetchErr != nil {
				return fmt.Errorf("failed to fetch file %s from %s: %w", cfg.FileName, cfg.Name, fetchErr)
			}

		case len(cfg.Fields) == 1:
			data, fetchErr = a.ksmClient.GetSecretField(ctx, cfg.Name, cfg.Fields[0])
			if fetchErr != nil {
				return fmt.Errorf("failed to fetch field %s: %w", cfg.Fields[0], fetchErr)
			}

		default:
			secret, fetchErr := a.ksmClient.GetSecret(ctx, cfg.Name)
			if fetchErr != nil {
				return fetchErr
			}

			// Filter fields if specified
			if len(cfg.Fields) > 0 {
				filtered := make(map[string]interface{})
				for _, f := range cfg.Fields {
					if v, ok := secret.Fields[f]; ok {
						filtered[f] = v
					}
				}
				data, fetchErr = formatSecret(filtered, cfg)
			} else {
				data, fetchErr = formatSecret(secret.Fields, cfg)
			}

			if fetchErr != nil {
				return fmt.Errorf("failed to format secret: %w", fetchErr)
			}
		}

		return nil
	}

	// Try to fetch with retry. A federated (OIDC) rejection is not retried: the same token
	// would be rejected again.
	err := retry.WithRetry(ctx, retry.DefaultConfig(), func() error {
		return permanentIfRejected(fetch())
	})
	if err != nil {
		a.ksmClient.LogOIDCRejection(err)
		key := cfg.cacheKey()
		// All retries failed - try cache (keyed per-entry by output path)
		if cached, ok := a.secretCache.Get(key); ok {
			age := a.secretCache.Age(key)
			a.logger.Warn("using cached secret (Keeper unavailable after retry)",
				zap.String("secret", cfg.Name),
				zap.String("path", cfg.Path),
				zap.Duration("cache_age", age),
				zap.Error(err))

			return a.writeSecretFile(cfg.Path, cached.Data)
		}

		// Classify: a missing/unmatched record is not the same as Keeper being unreachable.
		reason := "keeper API unavailable"
		if strings.Contains(err.Error(), "no record found") || strings.Contains(err.Error(), "no records match") {
			reason = "secret not found (or no fields matched)"
		} else if ksm.IsOIDCRejection(err) {
			reason = "keeper rejected the federated (OIDC) request"
		}

		// No cache available
		if a.config.FailOnError {
			return fmt.Errorf("%s and no cached value: %w", reason, err)
		}

		// Graceful degradation: tolerated (fail-on-error=false), but nothing was written.
		a.logger.Error("secret unavailable, no cache, continuing in degraded mode",
			zap.String("secret", cfg.Name),
			zap.String("path", cfg.Path),
			zap.String("reason", reason),
			zap.Error(err))
		return errSecretDegraded
	}

	// Success - cache the data (keyed per-entry by output path)
	a.secretCache.Set(cfg.cacheKey(), data)

	// Write to file
	return a.writeSecretFile(cfg.Path, data)
}

// permanentIfRejected marks a Keeper rejection of a federated (OIDC) request (401/403) as
// permanent so it is not retried. 5xx replies, throttling and network errors are retried.
func permanentIfRejected(err error) error {
	if ksm.IsOIDCRejection(err) {
		return retry.Permanent(err)
	}
	return err
}

// fetchSecretsFromFolder fetches all secrets from a folder
func (a *Agent) fetchSecretsFromFolder(ctx context.Context, cfg FolderConfig) (int, error) {
	a.logger.Debug("fetching secrets from folder",
		zap.String("folderUID", cfg.FolderUID),
		zap.String("folderPath", cfg.FolderPath),
		zap.String("outputPath", cfg.OutputPath))

	// Resolve folder UID from path if needed
	folderUID := cfg.FolderUID
	if folderUID == "" && cfg.FolderPath != "" {
		// Build folder tree to resolve path
		tree, err := a.ksmClient.BuildFolderTree(ctx)
		if err != nil {
			return 0, fmt.Errorf("failed to build folder tree: %w", err)
		}

		// Resolve folder path to UID
		resolvedUID, err := tree.ResolvePath(cfg.FolderPath)
		if err != nil {
			return 0, fmt.Errorf("failed to resolve folder path '%s': %w", cfg.FolderPath, err)
		}

		folderUID = resolvedUID
		a.logger.Debug("resolved folder path to UID",
			zap.String("folderPath", cfg.FolderPath),
			zap.String("folderUID", folderUID))
	}

	if folderUID == "" {
		return 0, fmt.Errorf("either folderUid or folderPath must be specified")
	}

	secrets, err := a.ksmClient.GetSecretsInFolder(ctx, folderUID)
	if err != nil {
		return 0, fmt.Errorf("failed to get secrets from folder: %w", err)
	}

	// Write each secret to a file
	count := 0
	for _, secret := range secrets {
		// Generate filename from title
		filename := sanitizeFilename(secret.Title) + ".json"
		path := filepath.Join(cfg.OutputPath, filename)

		data, err := json.MarshalIndent(secret.Fields, "", "  ")
		if err != nil {
			a.logger.Warn("failed to marshal secret from folder",
				zap.String("title", secret.Title),
				zap.Error(err))
			continue
		}

		if err := a.writeSecretFile(path, data); err != nil {
			a.logger.Warn("failed to write secret from folder",
				zap.String("title", secret.Title),
				zap.String("path", path),
				zap.Error(err))
			continue
		}
		count++
	}

	a.logger.Debug("fetched secrets from folder",
		zap.String("folderUID", cfg.FolderUID),
		zap.Int("count", count))

	return count, nil
}

// sanitizeFilename converts a string to a safe filename
func sanitizeFilename(name string) string {
	// Replace unsafe characters
	safe := make([]byte, 0, len(name))
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			safe = append(safe, c)
		} else if c == ' ' {
			safe = append(safe, '-')
		}
	}
	return string(safe)
}

// writeSecretFile writes secret data to the specified path
func (a *Agent) writeSecretFile(path string, data []byte) error {
	// Ensure directory exists
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", dir, err)
	}

	// Write to temp file first, then rename (atomic). Mode 0440 (owner+group read) so an
	// app container running a non-root UID can read the file when the pod sets a matching
	// fsGroup; still no world access.
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0440); err != nil {
		return fmt.Errorf("failed to write temp file: %w", err)
	}

	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath) // Clean up on failure, ignore errors
		return fmt.Errorf("failed to rename temp file: %w", err)
	}

	a.logger.Debug("secret written", zap.String("path", path), zap.Int("bytes", len(data)))
	return nil
}

// formatSecret formats secret data according to the configuration.
// Supports templates, multiple formats, and maintains backward compatibility.
// This follows Clean Architecture by delegating rendering to specialized functions.
func formatSecret(data map[string]interface{}, cfg SecretConfig) ([]byte, error) {
	// If template is specified, use template rendering
	if cfg.Template != "" {
		return renderTemplate(data, cfg.Template)
	}

	// Otherwise use format-based rendering
	switch cfg.Format {
	case "json", "":
		return json.MarshalIndent(data, "", "  ")
	case "env":
		return formatAsEnv(data), nil
	case "properties":
		return formatAsProperties(data), nil
	case "yaml":
		return formatAsYAML(data)
	case "ini":
		return formatAsINI(data), nil
	case "raw":
		// For single values, return raw
		if len(data) == 1 {
			for _, v := range data {
				switch val := v.(type) {
				case string:
					return []byte(val), nil
				case []byte:
					return val, nil
				default:
					return json.Marshal(v)
				}
			}
		}
		return json.Marshal(data)
	default:
		return json.MarshalIndent(data, "", "  ")
	}
}

// formatAsEnv formats data as environment variable file
func formatAsEnv(data map[string]interface{}) []byte {
	var result []byte
	for k, v := range data {
		var value string
		switch val := v.(type) {
		case string:
			value = val
		case []byte:
			value = string(val)
		default:
			jsonBytes, _ := json.Marshal(v)
			value = string(jsonBytes)
		}
		// Escape quotes and newlines for env format
		value = escapeEnvValue(value)
		result = append(result, []byte(fmt.Sprintf("%s=%s\n", toEnvKey(k), value))...)
	}
	return result
}

// toEnvKey converts a field name to environment variable style
func toEnvKey(key string) string {
	// Convert to uppercase and replace non-alphanumeric with underscore
	result := make([]byte, 0, len(key))
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c >= 'a' && c <= 'z' {
			result = append(result, c-32) // To uppercase
		} else if c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			result = append(result, c)
		} else {
			result = append(result, '_')
		}
	}
	return string(result)
}

// escapeEnvValue escapes a value for use in an env file
func escapeEnvValue(value string) string {
	// Quote values containing any character significant to a shell that `source`s the file,
	// not just whitespace/quotes — otherwise $, #, \, and backticks corrupt or expand the value.
	needsQuotes := value == ""
	for _, c := range value {
		if c == ' ' || c == '\n' || c == '\t' || c == '"' || c == '\'' || c == '=' ||
			c == '$' || c == '#' || c == '\\' || c == '`' || c == '!' || c == '&' ||
			c == '|' || c == ';' || c == '<' || c == '>' || c == '(' || c == ')' ||
			c == '*' || c == '?' || c == '~' {
			needsQuotes = true
			break
		}
	}
	if needsQuotes {
		// Wrap in single quotes; close, escape and reopen around each embedded quote.
		return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
	}
	return value
}

// updateK8sSecrets updates K8s Secrets during rotation (v0.9.0)
func (a *Agent) updateK8sSecrets(ctx context.Context) error {
	if a.k8sClient == nil {
		return nil // Rotation not enabled
	}

	namespace := a.config.K8sSecretNamespace
	if namespace == "" {
		// Try to get namespace from pod environment
		namespace = os.Getenv("POD_NAMESPACE")
		if namespace == "" {
			namespace = "default"
		}
	}

	// Update K8s Secrets for each secret configured for K8s Secret injection
	for _, secretCfg := range a.config.Secrets {
		if !secretCfg.InjectAsK8sSecret || secretCfg.K8sSecretName == "" {
			continue
		}

		// Fetch updated secret from KSM
		var data *ksm.SecretData
		var err error

		if secretCfg.Notation != "" {
			// Handle notation
			notationData, notationErr := a.ksmClient.GetNotation(ctx, secretCfg.Notation)
			if notationErr != nil {
				a.logger.Error("failed to fetch notation for K8s Secret update",
					zap.String("notation", secretCfg.Notation),
					zap.Error(notationErr))
				continue
			}
			data = &ksm.SecretData{
				Fields: map[string]interface{}{
					"value": string(notationData),
				},
			}
		} else if secretCfg.IsFile {
			// Handle file
			fileData, fileErr := a.ksmClient.GetFileContent(ctx, secretCfg.Name, secretCfg.FileName)
			if fileErr != nil {
				a.logger.Error("failed to fetch file for K8s Secret update",
					zap.String("name", secretCfg.Name),
					zap.String("fileName", secretCfg.FileName),
					zap.Error(fileErr))
				continue
			}
			data = &ksm.SecretData{
				Fields: map[string]interface{}{
					secretCfg.FileName: fileData,
				},
			}
		} else {
			// Fetch regular secret
			data, err = a.ksmClient.GetSecret(ctx, secretCfg.Name)
			if err != nil {
				a.logger.Error("failed to fetch secret for K8s Secret update",
					zap.String("name", secretCfg.Name),
					zap.Error(err))
				continue
			}
		}

		// Get existing K8s Secret
		secret, err := a.k8sClient.CoreV1().Secrets(namespace).Get(ctx, secretCfg.K8sSecretName, metav1.GetOptions{})
		if err != nil {
			a.logger.Error("failed to get K8s Secret",
				zap.String("name", secretCfg.K8sSecretName),
				zap.Error(err))
			continue
		}

		secret.Data = rotatedSecretData(secret.Data, secretCfg, data, a.config.K8sSecretMode)

		// Update K8s Secret
		_, err = a.k8sClient.CoreV1().Secrets(namespace).Update(ctx, secret, metav1.UpdateOptions{})
		if err != nil {
			a.logger.Error("failed to update K8s Secret",
				zap.String("name", secretCfg.K8sSecretName),
				zap.Error(err))
		} else {
			a.logger.Info("updated K8s Secret",
				zap.String("name", secretCfg.K8sSecretName),
				zap.String("namespace", namespace))
		}
	}

	return nil
}

// k8sSecretDataFor builds the Secret data for one entry. It selects keys exactly like the
// webhook's buildK8sSecret does at creation (key mapping, then selected fields, then all
// fields), so a rotation does not change the Secret's shape.
func k8sSecretDataFor(secretCfg SecretConfig, data *ksm.SecretData) map[string][]byte {
	out := make(map[string][]byte)
	switch {
	case len(secretCfg.K8sSecretKeys) > 0:
		for keeperField, k8sKey := range secretCfg.K8sSecretKeys {
			if value, ok := data.Fields[keeperField]; ok {
				out[k8sKey] = valueToBytes(value)
			}
		}
	case len(secretCfg.Fields) > 0:
		for _, field := range secretCfg.Fields {
			if value, ok := data.Fields[field]; ok {
				out[field] = valueToBytes(value)
			}
		}
	default:
		for field, value := range data.Fields {
			out[field] = valueToBytes(value)
		}
	}
	return out
}

// rotatedSecretData returns the Secret data after a rotation, following the same
// k8s-secret-mode the webhook applied at creation. "overwrite" (the default) and "fail"
// mean the webhook wrote the whole Secret, so the data is replaced. "merge" adds the new keys
// on top of the existing ones; "skip-if-exists" merges too, so keys in a Secret the user
// created themselves are never dropped.
func rotatedSecretData(existing map[string][]byte, secretCfg SecretConfig, data *ksm.SecretData, mode string) map[string][]byte {
	fresh := k8sSecretDataFor(secretCfg, data)
	switch mode {
	case "", "overwrite", "fail":
		return fresh
	}
	merged := make(map[string][]byte)
	for k, v := range existing {
		merged[k] = v
	}
	for k, v := range fresh {
		merged[k] = v
	}
	return merged
}

// valueToBytes converts a value to []byte for K8s Secret
func valueToBytes(value interface{}) []byte {
	switch v := value.(type) {
	case string:
		return []byte(v)
	case []byte:
		return v
	default:
		// JSON encode complex types
		data, _ := json.Marshal(v)
		return data
	}
}

// startHealthServer starts the health check HTTP server
func (a *Agent) startHealthServer() {
	mux := http.NewServeMux()

	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if a.healthy.Load() {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("unhealthy"))
		}
	})

	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if a.ready.Load() {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("not ready"))
		}
	})

	// Prometheus metrics endpoint
	mux.Handle("/metrics", promhttp.Handler())

	port := a.config.HealthPort
	if port == 0 {
		port = DefaultHealthPort
	}
	addr := fmt.Sprintf(":%d", port)
	server := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	a.logger.Info("starting health server", zap.String("addr", addr))
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		a.logger.Error("health server error", zap.Error(err))
	}
}
