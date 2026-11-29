package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func defaultsPod(ann map[string]string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Annotations: ann}}
}

var clusterDefaults = Defaults{KSMConfig: "cluster-ksm", RefreshInterval: "90s", FailOnError: false}

func TestParseAnnotationsWithDefaults_FillsUnsetValues(t *testing.T) {
	cfg, err := ParseAnnotationsWithDefaults(defaultsPod(map[string]string{
		AnnotationInject: "true",
		AnnotationSecret: "demo",
	}), clusterDefaults)
	require.NoError(t, err)
	assert.Equal(t, "cluster-ksm", cfg.AuthSecretName)
	assert.Equal(t, "90s", cfg.RefreshInterval)
	assert.False(t, cfg.FailOnError)
}

func TestParseAnnotationsWithDefaults_AnnotationsWin(t *testing.T) {
	cfg, err := ParseAnnotationsWithDefaults(defaultsPod(map[string]string{
		AnnotationInject:          "true",
		AnnotationSecret:          "demo",
		AnnotationKSMConfig:       "team-ksm",
		AnnotationRefreshInterval: "10m",
		AnnotationFailOnError:     "true",
	}), clusterDefaults)
	require.NoError(t, err)
	assert.Equal(t, "team-ksm", cfg.AuthSecretName)
	assert.Equal(t, "10m", cfg.RefreshInterval)
	assert.True(t, cfg.FailOnError)

	legacy, err := ParseAnnotationsWithDefaults(defaultsPod(map[string]string{
		AnnotationInject:           "true",
		AnnotationSecret:           "demo",
		AnnotationAuthSecretLegacy: "old-ksm",
	}), clusterDefaults)
	require.NoError(t, err)
	assert.Equal(t, "old-ksm", legacy.AuthSecretName, "the legacy annotation also beats the cluster default")
}

// Without a cluster default, a pod with no ksm-config annotation is still rejected as before.
func TestParseAnnotationsWithDefaults_NoDefaultKSMConfigStillRequired(t *testing.T) {
	_, err := ParseAnnotations(defaultsPod(map[string]string{AnnotationInject: "true", AnnotationSecret: "demo"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ksm-config annotation required")
}
