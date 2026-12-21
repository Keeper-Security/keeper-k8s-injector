package sidecar

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/keeper-security/keeper-k8s-injector/pkg/ksm"
	"github.com/keeper-security/keeper-k8s-injector/pkg/sidecar/retry"
	sdk "github.com/keeper-security/secrets-manager-go/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// Placeholder values only.
const (
	testFederatedConfig = `{"hostname":"keepersecurity.com","clientId":"PLACEHOLDER-NOT-A-REAL-CLIENT-ID","appKey":"PLACEHOLDER-NOT-A-REAL-APP-KEY","authType":"oauth"}`
	testKeyPairConfig   = `{"hostname":"keepersecurity.com","clientId":"PLACEHOLDER-NOT-A-REAL-CLIENT-ID","privateKey":"PLACEHOLDER-NOT-A-REAL-PRIVATE-KEY","appKey":"PLACEHOLDER-NOT-A-REAL-APP-KEY","serverPublicKeyId":"10"}`
)

func oidcAgent(t *testing.T, ksmConfig, tokenPath string) (*Agent, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zapcore.DebugLevel)
	agent, err := NewAgent(&AgentConfig{
		Mode:        ModeInit,
		FailOnError: true,
		Secrets:     []SecretConfig{{Name: "db", Path: filepath.Join(t.TempDir(), "db.json"), Format: "json"}},
		KSMConfig:   ksmConfig,
		AuthMethod:  "oidc",
		OIDC:        &ksm.OIDCConfig{TokenPath: tokenPath},
		Logger:      zap.New(core),
	})
	require.NoError(t, err)
	return agent, logs
}

func TestAgent_OIDCRefusesKeyPairConfig(t *testing.T) {
	agent, _ := oidcAgent(t, testKeyPairConfig, filepath.Join(t.TempDir(), "token"))

	err := agent.Run(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "requires a federated KSM config")
}

// The agent passes the token file to the client: with the file missing, the fetch fails
// locally (before anything is sent) with an error that points at the token volume.
func TestAgent_OIDCUsesTokenFile(t *testing.T) {
	agent, logs := oidcAgent(t, testFederatedConfig, filepath.Join(t.TempDir(), "token"))

	err := agent.Run(context.Background())

	require.Error(t, err)
	var found bool
	for _, e := range logs.FilterMessage("failed to fetch secret").All() {
		if strings.Contains(e.ContextMap()["error"].(string), "is the projected ServiceAccount token volume mounted?") {
			found = true
		}
	}
	assert.True(t, found, "fetch error should name the missing token file")
}

func oidcFailure(status int, message string) error {
	return fmt.Errorf("failed to get secrets: POST Error: %w", &sdk.OidcRequestError{
		TokenSource: "ClientOptions.OidcTokenFunc",
		Err:         &sdk.KeeperHTTPError{StatusCode: status, ResultCode: "access_denied", Message: message},
	})
}

// A 401/403 federated rejection is final; 5xx (including 500 "Unable to verify token",
// which can be transient, KSM-2094), throttling and network errors are retried.
func TestPermanentIfRejected_RetryCounts(t *testing.T) {
	cfg := retry.Config{MaxAttempts: 3, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}
	cases := []struct {
		name     string
		err      error
		attempts int
	}{
		{"403 Token is invalid", oidcFailure(403, "Token is invalid"), 1},
		{"401", oidcFailure(401, "Token is invalid"), 1},
		{"500 Unable to verify token", oidcFailure(500, "Unable to verify token"), 3},
		{"network", errors.New("dial tcp: i/o timeout"), 3},
		{"key-pair 403", &sdk.KeeperHTTPError{StatusCode: 403, Message: "Signature is invalid"}, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			err := retry.WithRetry(context.Background(), cfg, func() error {
				attempts++
				return permanentIfRejected(tc.err)
			})

			require.Error(t, err)
			assert.Equal(t, tc.attempts, attempts)
			var oidcErr *sdk.OidcRequestError
			if errors.As(tc.err, &oidcErr) {
				assert.True(t, errors.As(err, &oidcErr), "OidcRequestError still reachable")
			}
		})
	}
}

// End to end through the agent against a local stand-in for the Keeper API: a 403 rejection is
// sent once and logged once as a warning without a stack trace; a 500 is retried and still
// logged once. The SDK always connects to port 443, so this needs to bind 127.0.0.1:443 (root
// in the Docker test container) and is skipped where that is not allowed.
func TestAgent_OIDCRejectionRetriesAndLogging(t *testing.T) {
	for _, tc := range []struct {
		status   int
		message  string
		requests int32
	}{
		{http.StatusForbidden, "Token is invalid", 1},
		{http.StatusInternalServerError, "Unable to verify token", 3},
	} {
		t.Run(tc.message, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:443")
			if err != nil {
				t.Skipf("cannot bind 127.0.0.1:443: %v", err)
			}
			var requests atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprintf(w, `{"result_code":"access_denied","message":%q}`, tc.message)
			}))
			_ = srv.Listener.Close()
			srv.Listener = listener
			srv.StartTLS()
			defer srv.Close()
			t.Setenv("KSM_SKIP_VERIFY", "true")

			tokenPath := filepath.Join(t.TempDir(), "token")
			require.NoError(t, os.WriteFile(tokenPath, []byte("eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ0In0.TOKENMARKERdoNotLog"), 0o600))
			core, logs := observer.New(zapcore.DebugLevel)
			agent, err := NewAgent(&AgentConfig{
				Mode:        ModeInit,
				FailOnError: true,
				Secrets:     []SecretConfig{{Name: "db", Path: filepath.Join(t.TempDir(), "db.json"), Format: "json"}},
				KSMConfig:   strings.Replace(testFederatedConfig, "keepersecurity.com", "127.0.0.1", 1),
				AuthMethod:  "oidc",
				OIDC:        &ksm.OIDCConfig{TokenPath: tokenPath, Subject: "system:serviceaccount:team-a:app-sa"},
				Logger:      zap.New(core, zap.AddStacktrace(zapcore.ErrorLevel)),
			})
			require.NoError(t, err)

			require.Error(t, agent.Run(context.Background()))

			assert.Equal(t, tc.requests, requests.Load())
			advice := logs.FilterMessage("Keeper rejected the federated (OIDC) request").All()
			require.Len(t, advice, 1)
			assert.Equal(t, zapcore.WarnLevel, advice[0].Level)
			assert.Empty(t, advice[0].Stack)
			assert.Equal(t, int64(tc.status), advice[0].ContextMap()["status"])
			for _, e := range logs.All() {
				assert.NotContains(t, fmt.Sprint(e.Message, e.ContextMap()), "TOKENMARKER")
			}
		})
	}
}
