package webhook

import (
	"context"
	"testing"

	"github.com/keeper-security/keeper-k8s-injector/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func mutateWithAnnotations(t *testing.T, annotations map[string]string) *corev1.Pod {
	t.Helper()
	m := newTestMutator(t)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "team-a", Annotations: annotations},
		Spec: corev1.PodSpec{
			ServiceAccountName: "app-sa",
			Containers:         []corev1.Container{{Name: "app", Image: "busybox"}},
		},
	}
	cfg, err := config.ParseAnnotations(pod)
	require.NoError(t, err)
	require.NoError(t, m.mutatePod(context.Background(), pod, cfg, false))
	return pod
}

func findContainer(t *testing.T, containers []corev1.Container, name string) corev1.Container {
	t.Helper()
	for _, c := range containers {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("container %s not found", name)
	return corev1.Container{}
}

func envByName(env []corev1.EnvVar) map[string]corev1.EnvVar {
	out := map[string]corev1.EnvVar{}
	for _, e := range env {
		out[e.Name] = e
	}
	return out
}

func envNames(env []corev1.EnvVar) []string {
	names := make([]string, 0, len(env))
	for _, e := range env {
		names = append(names, e.Name)
	}
	return names
}

func mountNames(mounts []corev1.VolumeMount) []string {
	names := make([]string, 0, len(mounts))
	for _, vm := range mounts {
		names = append(names, vm.Name)
	}
	return names
}

func volumeNames(volumes []corev1.Volume) []string {
	names := make([]string, 0, len(volumes))
	for _, v := range volumes {
		names = append(names, v.Name)
	}
	return names
}

func TestMutatePod_OIDCAddsProjectedTokenVolume(t *testing.T) {
	pod := mutateWithAnnotations(t, map[string]string{
		"keeper.security/inject":                "true",
		"keeper.security/auth-method":           "oidc",
		"keeper.security/ksm-config":            "keeper-federated",
		"keeper.security/oidc-audience":         "https://keepersecurity.eu",
		"keeper.security/oidc-token-expiration": "1800",
		"keeper.security/secret":                "db",
	})

	var vol *corev1.Volume
	for i := range pod.Spec.Volumes {
		if pod.Spec.Volumes[i].Name == "keeper-oidc-token" {
			vol = &pod.Spec.Volumes[i]
		}
	}
	require.NotNil(t, vol, "projected token volume missing")
	require.NotNil(t, vol.Projected)
	require.Len(t, vol.Projected.Sources, 1)
	sat := vol.Projected.Sources[0].ServiceAccountToken
	require.NotNil(t, sat)
	assert.Equal(t, "https://keepersecurity.eu", sat.Audience)
	require.NotNil(t, sat.ExpirationSeconds)
	assert.Equal(t, int64(1800), *sat.ExpirationSeconds)
	assert.Equal(t, "token", sat.Path)

	for _, c := range []corev1.Container{
		findContainer(t, pod.Spec.InitContainers, "keeper-secrets-init"),
		findContainer(t, pod.Spec.Containers, "keeper-secrets-sidecar"),
	} {
		t.Run(c.Name, func(t *testing.T) {
			var mount *corev1.VolumeMount
			for i := range c.VolumeMounts {
				if c.VolumeMounts[i].Name == "keeper-oidc-token" {
					mount = &c.VolumeMounts[i]
				}
			}
			require.NotNil(t, mount, "token mount missing")
			assert.Equal(t, "/var/run/secrets/keeper.security/oidc", mount.MountPath)
			assert.True(t, mount.ReadOnly)

			env := envByName(c.Env)
			assert.Equal(t, "/var/run/secrets/keeper.security/oidc/token", env["KSM_OIDC_TOKEN_FILE"].Value)
			assert.Equal(t, "https://keepersecurity.eu", env["KEEPER_OIDC_AUDIENCE"].Value)
			require.NotNil(t, env["POD_SERVICE_ACCOUNT"].ValueFrom)
			assert.Equal(t, "spec.serviceAccountName", env["POD_SERVICE_ACCOUNT"].ValueFrom.FieldRef.FieldPath)

			// The federated config still comes from the ksm-config Secret.
			authCfg := env["KEEPER_AUTH_CONFIG"]
			require.NotNil(t, authCfg.ValueFrom)
			require.NotNil(t, authCfg.ValueFrom.SecretKeyRef)
			assert.Equal(t, "keeper-federated", authCfg.ValueFrom.SecretKeyRef.Name)
			assert.Equal(t, "config", authCfg.ValueFrom.SecretKeyRef.Key)
		})
	}

	// The application container gets the secrets volume, never the token.
	app := findContainer(t, pod.Spec.Containers, "app")
	assert.Equal(t, []string{"keeper-secrets"}, mountNames(app.VolumeMounts))
	assert.Empty(t, app.Env)
}

func TestMutatePod_OIDCDefaults(t *testing.T) {
	pod := mutateWithAnnotations(t, map[string]string{
		"keeper.security/inject":      "true",
		"keeper.security/auth-method": "oidc",
		"keeper.security/ksm-config":  "keeper-federated",
		"keeper.security/secret":      "db",
		"keeper.security/init-only":   "true",
	})

	var sat *corev1.ServiceAccountTokenProjection
	for _, v := range pod.Spec.Volumes {
		if v.Name == "keeper-oidc-token" {
			sat = v.Projected.Sources[0].ServiceAccountToken
		}
	}
	require.NotNil(t, sat)
	assert.Equal(t, "https://keepersecurity.com", sat.Audience)
	assert.Equal(t, int64(3600), *sat.ExpirationSeconds)

	initC := findContainer(t, pod.Spec.InitContainers, "keeper-secrets-init")
	assert.Contains(t, mountNames(initC.VolumeMounts), "keeper-oidc-token")
}

// Every other auth method must produce exactly the pod spec it produced before oidc support:
// no token volume, no token mount, no OIDC env vars.
func TestMutatePod_NonOIDCMethodsUnchanged(t *testing.T) {
	cases := []struct {
		method  string
		extra   map[string]string
		wantEnv []string
	}{
		{"", nil, []string{"KEEPER_CONFIG", "POD_NAMESPACE", "KEEPER_AUTH_CONFIG"}},
		{"secret", nil, []string{"KEEPER_CONFIG", "POD_NAMESPACE", "KEEPER_AUTH_CONFIG"}},
		{"aws-secrets-manager", map[string]string{"keeper.security/aws-secret-id": "ksm"}, []string{"KEEPER_CONFIG", "POD_NAMESPACE"}},
		{"gcp-secret-manager", map[string]string{"keeper.security/gcp-secret-id": "projects/p/secrets/ksm"}, []string{"KEEPER_CONFIG", "POD_NAMESPACE"}},
		{"azure-key-vault", map[string]string{"keeper.security/azure-vault-name": "v", "keeper.security/azure-secret-name": "ksm"}, []string{"KEEPER_CONFIG", "POD_NAMESPACE"}},
	}
	for _, tc := range cases {
		t.Run("method="+tc.method, func(t *testing.T) {
			annotations := map[string]string{
				"keeper.security/inject":                "true",
				"keeper.security/ksm-config":            "keeper-auth",
				"keeper.security/secret":                "db",
				"keeper.security/oidc-audience":         "https://keepersecurity.eu",
				"keeper.security/oidc-token-expiration": "1800",
			}
			if tc.method != "" {
				annotations["keeper.security/auth-method"] = tc.method
			}
			for k, v := range tc.extra {
				annotations[k] = v
			}

			pod := mutateWithAnnotations(t, annotations)

			assert.Equal(t, []string{"keeper-secrets"}, volumeNames(pod.Spec.Volumes))
			for _, c := range []corev1.Container{
				findContainer(t, pod.Spec.InitContainers, "keeper-secrets-init"),
				findContainer(t, pod.Spec.Containers, "keeper-secrets-sidecar"),
			} {
				assert.Equal(t, []string{"keeper-secrets"}, mountNames(c.VolumeMounts), c.Name)
				assert.False(t, c.VolumeMounts[0].ReadOnly, c.Name)
				assert.Equal(t, tc.wantEnv, envNames(c.Env), c.Name)
			}
		})
	}
}

// Env-var and K8s-Secret injection fetch in the webhook at admission, before the pod's token
// exists, so oidc is refused there with a message that says what to use instead.
func TestCreateKSMClient_RejectsOIDC(t *testing.T) {
	m := newTestMutator(t)

	_, err := m.createKSMClient(context.Background(), "team-a", &config.InjectionConfig{
		AuthMethod:     "oidc",
		AuthSecretName: "keeper-federated",
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "auth-method oidc is not supported with env-var or K8s-Secret injection yet")
	assert.Contains(t, err.Error(), "Use file injection")
}

func TestMutatePod_OIDCWithEnvVarInjectionFails(t *testing.T) {
	m := newTestMutator(t)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "team-a", Annotations: map[string]string{
			"keeper.security/inject":          "true",
			"keeper.security/auth-method":     "oidc",
			"keeper.security/ksm-config":      "keeper-federated",
			"keeper.security/inject-env-vars": "true",
			"keeper.security/secret":          "db",
		}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "busybox"}}},
	}
	cfg, err := config.ParseAnnotations(pod)
	require.NoError(t, err)

	err = m.mutatePod(context.Background(), pod, cfg, false)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "auth-method oidc is not supported with env-var or K8s-Secret injection yet")
}
