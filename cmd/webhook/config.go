package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/keeper-security/keeper-k8s-injector/pkg/webhook"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// Environment variables the Helm chart sets from its values (the chart's ConfigMap). An unset
// variable keeps the built-in default.
const (
	envExcludedNamespaces = "KEEPER_EXCLUDED_NAMESPACES" // comma-separated; set but empty excludes none
	envRefreshInterval    = "KEEPER_REFRESH_INTERVAL"
	envDefaultFailOnError = "KEEPER_DEFAULT_FAIL_ON_ERROR"
	envDefaultKSMConfig   = "KEEPER_DEFAULT_KSM_CONFIG"
	envSidecarPullPolicy  = "KEEPER_SIDECAR_IMAGE_PULL_POLICY"
	envSidecarCPURequest  = "KEEPER_SIDECAR_CPU_REQUEST"
	envSidecarMemRequest  = "KEEPER_SIDECAR_MEMORY_REQUEST"
	envSidecarCPULimit    = "KEEPER_SIDECAR_CPU_LIMIT"
	envSidecarMemLimit    = "KEEPER_SIDECAR_MEMORY_LIMIT"
	// envCACertFile is a CA certificate the webhook itself trusts, for the Keeper calls it makes
	// at admission (K8s Secret and env-var injection) behind TLS-inspecting proxies.
	envCACertFile = "KEEPER_CA_CERT_FILE"
)

// webhookConfigFromEnv builds the webhook configuration from the environment, rejecting
// invalid values at startup rather than at admission time.
func webhookConfigFromEnv(sidecarImage string, lookup func(string) (string, bool)) (*webhook.WebhookConfig, error) {
	cfg := webhook.DefaultWebhookConfig()
	cfg.SidecarImage = sidecarImage

	get := func(key string, into *string) {
		if v, ok := lookup(key); ok && strings.TrimSpace(v) != "" {
			*into = strings.TrimSpace(v)
		}
	}

	if v, ok := lookup(envExcludedNamespaces); ok {
		cfg.ExcludedNamespaces = nil
		for _, ns := range strings.Split(v, ",") {
			if ns = strings.TrimSpace(ns); ns != "" {
				cfg.ExcludedNamespaces = append(cfg.ExcludedNamespaces, ns)
			}
		}
	}

	get(envRefreshInterval, &cfg.DefaultRefreshInterval)
	if d, err := time.ParseDuration(cfg.DefaultRefreshInterval); err != nil || d <= 0 {
		return nil, fmt.Errorf("%s=%q: must be a positive duration such as 5m", envRefreshInterval, cfg.DefaultRefreshInterval)
	}

	if v, ok := lookup(envDefaultFailOnError); ok && strings.TrimSpace(v) != "" {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return nil, fmt.Errorf("%s=%q: must be true or false", envDefaultFailOnError, v)
		}
		cfg.DefaultFailOnError = b
	}

	get(envDefaultKSMConfig, &cfg.DefaultAuthSecretName)

	pullPolicy := string(cfg.SidecarImagePullPolicy)
	get(envSidecarPullPolicy, &pullPolicy)
	switch corev1.PullPolicy(pullPolicy) {
	case corev1.PullAlways, corev1.PullIfNotPresent, corev1.PullNever:
		cfg.SidecarImagePullPolicy = corev1.PullPolicy(pullPolicy)
	default:
		return nil, fmt.Errorf("%s=%q: must be Always, IfNotPresent or Never", envSidecarPullPolicy, pullPolicy)
	}

	for _, q := range []struct {
		env  string
		into *string
	}{
		{envSidecarCPURequest, &cfg.CPURequest},
		{envSidecarMemRequest, &cfg.MemoryRequest},
		{envSidecarCPULimit, &cfg.CPULimit},
		{envSidecarMemLimit, &cfg.MemoryLimit},
	} {
		get(q.env, q.into)
		if _, err := resource.ParseQuantity(*q.into); err != nil {
			return nil, fmt.Errorf("%s=%q: not a valid quantity: %w", q.env, *q.into, err)
		}
	}

	return cfg, nil
}
