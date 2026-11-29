package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

func lookupFrom(env map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := env[k]; return v, ok }
}

func TestWebhookConfigFromEnv_DefaultsWhenUnset(t *testing.T) {
	cfg, err := webhookConfigFromEnv("img:1", lookupFrom(nil))
	require.NoError(t, err)
	assert.Equal(t, "img:1", cfg.SidecarImage)
	assert.Equal(t, []string{"kube-system", "kube-public", "kube-node-lease"}, cfg.ExcludedNamespaces)
	assert.Equal(t, "5m", cfg.DefaultRefreshInterval)
	assert.True(t, cfg.DefaultFailOnError)
	assert.Empty(t, cfg.DefaultAuthSecretName)
	assert.Equal(t, corev1.PullIfNotPresent, cfg.SidecarImagePullPolicy)
	assert.Equal(t, []string{"10m", "32Mi", "50m", "64Mi"}, []string{cfg.CPURequest, cfg.MemoryRequest, cfg.CPULimit, cfg.MemoryLimit})
}

// The chart renders every value into these variables; each one must take effect.
func TestWebhookConfigFromEnv_ChartValues(t *testing.T) {
	cfg, err := webhookConfigFromEnv("img:1", lookupFrom(map[string]string{
		envExcludedNamespaces: "kube-system, cert-manager ,,monitoring",
		envRefreshInterval:    "90s",
		envDefaultFailOnError: "false",
		envDefaultKSMConfig:   "cluster-ksm",
		envSidecarPullPolicy:  "Always",
		envSidecarCPURequest:  "20m",
		envSidecarMemRequest:  "48Mi",
		envSidecarCPULimit:    "100m",
		envSidecarMemLimit:    "128Mi",
	}))
	require.NoError(t, err)
	assert.Equal(t, []string{"kube-system", "cert-manager", "monitoring"}, cfg.ExcludedNamespaces)
	assert.Equal(t, "90s", cfg.DefaultRefreshInterval)
	assert.False(t, cfg.DefaultFailOnError)
	assert.Equal(t, "cluster-ksm", cfg.DefaultAuthSecretName)
	assert.Equal(t, corev1.PullAlways, cfg.SidecarImagePullPolicy)
	assert.Equal(t, []string{"20m", "48Mi", "100m", "128Mi"}, []string{cfg.CPURequest, cfg.MemoryRequest, cfg.CPULimit, cfg.MemoryLimit})
}

// excludedNamespaces: [] in the chart renders an empty value, which must exclude nothing
// rather than fall back to the built-in list.
func TestWebhookConfigFromEnv_EmptyExcludedNamespacesExcludesNone(t *testing.T) {
	cfg, err := webhookConfigFromEnv("img:1", lookupFrom(map[string]string{envExcludedNamespaces: ""}))
	require.NoError(t, err)
	assert.Empty(t, cfg.ExcludedNamespaces)
}

func TestWebhookConfigFromEnv_RejectsInvalidValues(t *testing.T) {
	for env, val := range map[string]string{
		envRefreshInterval:    "five minutes",
		envDefaultFailOnError: "sometimes",
		envSidecarPullPolicy:  "IfMissing",
		envSidecarCPURequest:  "lots",
		envSidecarMemLimit:    "64 MB",
	} {
		t.Run(env, func(t *testing.T) {
			_, err := webhookConfigFromEnv("img:1", lookupFrom(map[string]string{env: val}))
			require.Error(t, err)
			assert.Contains(t, err.Error(), env)
		})
	}
	_, err := webhookConfigFromEnv("img:1", lookupFrom(map[string]string{envRefreshInterval: "-1m"}))
	require.Error(t, err, "a negative refresh interval must be rejected")
}
