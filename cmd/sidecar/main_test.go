package main

import (
	"encoding/json"
	"testing"
)

// TestSecretEntryRoundTripsAllFields guards against the class of bug where a field is emitted
// by the webhook into KEEPER_CONFIG but silently dropped here because secretEntry lacks it.
// Regression test for the Go-template drop (template was missing from secretEntry) and the
// per-secret K8s-Secret fields / rotation flags needed for sidecar K8s-Secret refresh.
func TestSecretEntryRoundTripsAllFields(t *testing.T) {
	js := `{
		"secrets": [{
			"name": "demo",
			"path": "/keeper/secrets/x.txt",
			"format": "json",
			"template": "{{ .login | upper }}",
			"fields": ["password"],
			"notation": "keeper://demo/field/password",
			"fileName": "cert.pem",
			"isFile": true,
			"injectAsK8sSecret": true,
			"k8sSecretName": "app-secrets",
			"k8sSecretKeys": {"login": "user"}
		}],
		"failOnError": true,
		"k8sSecretRotation": true,
		"k8sSecretNamespace": "ns1"
	}`

	var cfg secretsConfig
	if err := json.Unmarshal([]byte(js), &cfg); err != nil {
		t.Fatalf("unmarshal KEEPER_CONFIG: %v", err)
	}
	if len(cfg.Secrets) != 1 {
		t.Fatalf("want 1 secret, got %d", len(cfg.Secrets))
	}
	s := cfg.Secrets[0]
	if s.Template != "{{ .login | upper }}" {
		t.Errorf("Template dropped at deserialization: %q", s.Template)
	}
	if !s.InjectAsK8sSecret {
		t.Error("InjectAsK8sSecret dropped at deserialization")
	}
	if s.K8sSecretName != "app-secrets" {
		t.Errorf("K8sSecretName dropped: %q", s.K8sSecretName)
	}
	if s.K8sSecretKeys["login"] != "user" {
		t.Errorf("K8sSecretKeys dropped: %v", s.K8sSecretKeys)
	}
	if !cfg.K8sSecretRotation {
		t.Error("K8sSecretRotation dropped at deserialization")
	}
	if cfg.K8sSecretNamespace != "ns1" {
		t.Errorf("K8sSecretNamespace dropped: %q", cfg.K8sSecretNamespace)
	}
}

func TestOIDCConfigFromEnv(t *testing.T) {
	t.Setenv("KSM_OIDC_TOKEN_FILE", "/var/run/secrets/keeper.security/oidc/token")
	t.Setenv("KEEPER_OIDC_AUDIENCE", "https://keepersecurity.eu")
	t.Setenv("POD_NAMESPACE", "team-a")
	t.Setenv("POD_SERVICE_ACCOUNT", "app-sa")

	cfg, err := oidcConfigFromEnv()
	if err != nil {
		t.Fatalf("oidcConfigFromEnv() error = %v", err)
	}
	if cfg.TokenPath != "/var/run/secrets/keeper.security/oidc/token" {
		t.Errorf("TokenPath = %q", cfg.TokenPath)
	}
	if cfg.Audience != "https://keepersecurity.eu" {
		t.Errorf("Audience = %q", cfg.Audience)
	}
	if cfg.Subject != "system:serviceaccount:team-a:app-sa" {
		t.Errorf("Subject = %q", cfg.Subject)
	}
}

func TestOIDCConfigFromEnvRequiresTokenFile(t *testing.T) {
	t.Setenv("KSM_OIDC_TOKEN_FILE", "")

	if _, err := oidcConfigFromEnv(); err == nil {
		t.Fatal("expected an error when KSM_OIDC_TOKEN_FILE is not set")
	}
}

func TestOIDCConfigFromEnvSubjectNeedsBothParts(t *testing.T) {
	t.Setenv("KSM_OIDC_TOKEN_FILE", "/token")
	t.Setenv("POD_NAMESPACE", "team-a")
	t.Setenv("POD_SERVICE_ACCOUNT", "")

	cfg, err := oidcConfigFromEnv()
	if err != nil {
		t.Fatalf("oidcConfigFromEnv() error = %v", err)
	}
	if cfg.Subject != "" {
		t.Errorf("Subject = %q, want empty", cfg.Subject)
	}
}
