package config

import (
	"testing"

	sdk "github.com/keeper-security/secrets-manager-go/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func oidcPod(extra map[string]string) *corev1.Pod {
	annotations := map[string]string{
		AnnotationInject:     "true",
		AnnotationAuthMethod: "oidc",
		AnnotationKSMConfig:  "keeper-federated",
		AnnotationSecret:     "db",
	}
	for k, v := range extra {
		annotations[k] = v
	}
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: annotations}}
}

func TestParseAnnotations_OIDCDefaults(t *testing.T) {
	cfg, err := ParseAnnotations(oidcPod(nil))

	require.NoError(t, err)
	assert.Equal(t, AuthMethodOIDC, cfg.AuthMethod)
	assert.Equal(t, "keeper-federated", cfg.AuthSecretName)
	assert.Equal(t, "https://keepersecurity.com", cfg.OIDCAudience)
	assert.Equal(t, int64(3600), cfg.OIDCTokenExpiration)
}

func TestParseAnnotations_OIDCCustomValues(t *testing.T) {
	cfg, err := ParseAnnotations(oidcPod(map[string]string{
		AnnotationOIDCAudience:        "https://keepersecurity.eu",
		AnnotationOIDCTokenExpiration: "600",
	}))

	require.NoError(t, err)
	assert.Equal(t, "https://keepersecurity.eu", cfg.OIDCAudience)
	assert.Equal(t, int64(600), cfg.OIDCTokenExpiration)
}

func TestParseAnnotations_OIDCRequiresKSMConfig(t *testing.T) {
	pod := oidcPod(nil)
	delete(pod.Annotations, AnnotationKSMConfig)

	_, err := ParseAnnotations(pod)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "ksm-config annotation required when using oidc auth method")
}

func TestParseAnnotations_OIDCRejectsBadAudience(t *testing.T) {
	for _, audience := range []string{
		"",
		"keepersecurity.com",
		"http://keepersecurity.com",
		"https://",
		"https://keepersecurity.com/",
		"https://keepersecurity.com/api",
		"https://keepersecurity.com?x=1",
		"https://user@keepersecurity.com",
		"sts.amazonaws.com",
	} {
		t.Run(audience, func(t *testing.T) {
			_, err := ParseAnnotations(oidcPod(map[string]string{AnnotationOIDCAudience: audience}))

			require.Error(t, err)
			assert.Contains(t, err.Error(), AnnotationOIDCAudience)
		})
	}
}

func TestParseAnnotations_OIDCRejectsBadExpiration(t *testing.T) {
	for _, expiration := range []string{"", "abc", "599", "0", "-3600", "1h", "4294967297"} {
		t.Run(expiration, func(t *testing.T) {
			_, err := ParseAnnotations(oidcPod(map[string]string{AnnotationOIDCTokenExpiration: expiration}))

			require.Error(t, err)
			assert.Contains(t, err.Error(), AnnotationOIDCTokenExpiration)
		})
	}
}

func TestParseAnnotations_OIDCExpirationBounds(t *testing.T) {
	for _, expiration := range []string{"600", " 7200 ", "4294967296"} {
		t.Run(expiration, func(t *testing.T) {
			_, err := ParseAnnotations(oidcPod(map[string]string{AnnotationOIDCTokenExpiration: expiration}))

			require.NoError(t, err)
		})
	}
}

// The OIDC annotations only apply to auth-method oidc; other methods ignore them, so adding
// them to a pod that uses secret auth changes nothing.
func TestParseAnnotations_OIDCAnnotationsIgnoredForOtherMethods(t *testing.T) {
	pod := oidcPod(map[string]string{
		AnnotationOIDCAudience:        "not a url",
		AnnotationOIDCTokenExpiration: "1",
	})
	pod.Annotations[AnnotationAuthMethod] = "secret"

	cfg, err := ParseAnnotations(pod)

	require.NoError(t, err)
	assert.Equal(t, "secret", cfg.AuthMethod)
	assert.Empty(t, cfg.OIDCAudience)
	assert.Zero(t, cfg.OIDCTokenExpiration)
}

// The sidecar relies on the SDK reading this variable name.
func TestEnvOIDCTokenFileMatchesSDK(t *testing.T) {
	assert.Equal(t, sdk.EnvOidcTokenFile, EnvOIDCTokenFile)
}
