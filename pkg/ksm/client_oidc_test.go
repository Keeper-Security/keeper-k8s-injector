package ksm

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
	"sync"
	"testing"

	sdk "github.com/keeper-security/secrets-manager-go/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// Placeholder values only: no cryptographic parsing happens while building the client.
const (
	federatedConfig = `{"hostname":"keepersecurity.com","clientId":"PLACEHOLDER-NOT-A-REAL-CLIENT-ID","appKey":"PLACEHOLDER-NOT-A-REAL-APP-KEY","authType":"oauth"}`
	keyPairConfig   = `{"hostname":"keepersecurity.com","clientId":"PLACEHOLDER-NOT-A-REAL-CLIENT-ID","privateKey":"PLACEHOLDER-NOT-A-REAL-PRIVATE-KEY","appKey":"PLACEHOLDER-NOT-A-REAL-APP-KEY","serverPublicKeyId":"10"}`
	// fakeToken has the shape of a compact JWT. The marker makes any leak easy to find.
	fakeToken = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ0ZXN0In0.TOKENMARKERdoNotLog"
)

func writeToken(t *testing.T, token string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(path, []byte(token+"\n"), 0o600))
	return path
}

func observedLogger() (*zap.Logger, *observer.ObservedLogs) {
	core, logs := observer.New(zapcore.DebugLevel)
	return zap.New(core), logs
}

// allLogText flattens every captured entry, message and fields, for leak checks.
func allLogText(logs *observer.ObservedLogs) string {
	var b strings.Builder
	for _, e := range logs.All() {
		b.WriteString(e.Message)
		for k, v := range e.ContextMap() {
			fmt.Fprintf(&b, " %s=%v", k, v)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func TestNewClient_OIDCFederatedConfig(t *testing.T) {
	client, err := NewClient(context.Background(), Config{
		ConfigJSON: federatedConfig,
		AuthMethod: AuthMethodOIDC,
		OIDCConfig: &OIDCConfig{TokenPath: writeToken(t, fakeToken)},
	})

	require.NoError(t, err)
	require.NotNil(t, client)
	assert.True(t, client.sm.IsOidcConfig())
}

// oidc with a key-pair config is a misconfiguration: the pod would sign requests with the
// private key instead of using its ServiceAccount token.
func TestNewClient_OIDCRefusesKeyPairConfig(t *testing.T) {
	_, err := NewClient(context.Background(), Config{
		ConfigJSON: keyPairConfig,
		AuthMethod: AuthMethodOIDC,
		OIDCConfig: &OIDCConfig{TokenPath: writeToken(t, fakeToken)},
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), `requires a federated KSM config (authType "oauth")`)
}

func TestNewClient_OIDCRefusesInvalidFederatedConfig(t *testing.T) {
	for name, cfg := range map[string]string{
		"empty":            "",
		"mistyped":         strings.Replace(federatedConfig, `"oauth"`, `"OAuth"`, 1),
		"missing appKey":   `{"hostname":"keepersecurity.com","clientId":"PLACEHOLDER","authType":"oauth"}`,
		"missing clientId": `{"hostname":"keepersecurity.com","appKey":"PLACEHOLDER","authType":"oauth"}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NewClient(context.Background(), Config{
				ConfigJSON: cfg,
				AuthMethod: AuthMethodOIDC,
				OIDCConfig: &OIDCConfig{TokenPath: writeToken(t, fakeToken)},
			})

			require.Error(t, err)
		})
	}
}

// A key-pair config with secret auth must keep working exactly as before.
func TestNewClient_SecretAuthUnaffectedByOIDCConfig(t *testing.T) {
	client, err := NewClient(context.Background(), Config{ConfigJSON: keyPairConfig, AuthMethod: AuthMethodSecret})

	require.NoError(t, err)
	assert.False(t, client.sm.IsOidcConfig())
}

func TestTokenFileFunc_ReadsOnEveryCall(t *testing.T) {
	path := writeToken(t, "a.b.c")
	read := tokenFileFunc(path)

	token, err := read()
	require.NoError(t, err)
	assert.Equal(t, "a.b.c", token, "trailing newline is trimmed")

	// The kubelet rotates the token in place; the next request must see the new one.
	require.NoError(t, os.WriteFile(path, []byte("d.e.f"), 0o600))
	token, err = read()
	require.NoError(t, err)
	assert.Equal(t, "d.e.f", token)
}

func TestTokenFileFunc_Errors(t *testing.T) {
	_, err := tokenFileFunc(filepath.Join(t.TempDir(), "missing"))()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not exist")

	big := filepath.Join(t.TempDir(), "big")
	require.NoError(t, os.WriteFile(big, []byte(strings.Repeat("a", sdk.OidcTokenMaxLength+1)), 0o600))
	_, err = tokenFileFunc(big)()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "larger than")
	assert.NotContains(t, err.Error(), "aaaa")
}

// The token is resolved before anything is sent, so a missing token file fails the request
// locally with a message that points at the volume.
func TestClient_OIDCMissingTokenFileFailsBeforeSending(t *testing.T) {
	client, err := NewClient(context.Background(), Config{
		ConfigJSON: federatedConfig,
		AuthMethod: AuthMethodOIDC,
		OIDCConfig: &OIDCConfig{TokenPath: filepath.Join(t.TempDir(), "token")},
	})
	require.NoError(t, err)

	_, err = client.ListSecrets(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "is the projected ServiceAccount token volume mounted?")
}

func TestNewClient_OIDCAudienceMismatchWarns(t *testing.T) {
	logger, logs := observedLogger()

	_, err := NewClient(context.Background(), Config{
		ConfigJSON: strings.Replace(federatedConfig, "keepersecurity.com", "keepersecurity.eu", 1),
		AuthMethod: AuthMethodOIDC,
		OIDCConfig: &OIDCConfig{TokenPath: writeToken(t, fakeToken), Audience: "https://keepersecurity.com"},
		Logger:     logger,
	})

	require.NoError(t, err)
	warnings := logs.FilterMessageSnippet("audience does not match").All()
	require.Len(t, warnings, 1)
	assert.Equal(t, "https://keepersecurity.eu", warnings[0].ContextMap()["expectedAudience"])
}

func TestNewClient_OIDCAudienceMatchDoesNotWarn(t *testing.T) {
	logger, logs := observedLogger()

	_, err := NewClient(context.Background(), Config{
		ConfigJSON: federatedConfig,
		AuthMethod: AuthMethodOIDC,
		OIDCConfig: &OIDCConfig{TokenPath: writeToken(t, fakeToken), Audience: "https://keepersecurity.com"},
		Logger:     logger,
	})

	require.NoError(t, err)
	assert.Zero(t, logs.FilterMessageSnippet("audience does not match").Len())
}

func TestLogOIDCRejection_Advice(t *testing.T) {
	cases := map[string]string{
		"Token is invalid":                          "subject is exactly system:serviceaccount:team-a:app-sa",
		"Unable to verify token":                    "public HTTPS",
		"Federated authentication is not available": "does not have federated authentication enabled",
		"Something else":                            "check the federated client",
	}
	for message, wantAdvice := range cases {
		t.Run(message, func(t *testing.T) {
			logger, logs := observedLogger()
			c := &Client{logger: logger, oidcSubject: "system:serviceaccount:team-a:app-sa"}
			rejection := &sdk.OidcRequestError{
				TokenSource: "ClientOptions.OidcTokenFunc",
				Err:         &sdk.KeeperHTTPError{StatusCode: 401, ResultCode: "access_denied", Message: message},
			}

			c.LogOIDCRejection(fmt.Errorf("POST Error: %w", rejection))

			entries := logs.FilterMessage("Keeper rejected the federated (OIDC) request").All()
			require.Len(t, entries, 1)
			fields := entries[0].ContextMap()
			assert.Equal(t, zapcore.WarnLevel, entries[0].Level)
			assert.Equal(t, "ClientOptions.OidcTokenFunc", fields["tokenSource"])
			assert.Equal(t, "access_denied", fields["resultCode"])
			assert.Equal(t, message, fields["serverMessage"])
			assert.Equal(t, int64(401), fields["status"])
			assert.Equal(t, "system:serviceaccount:team-a:app-sa", fields["expectedSubject"])
			assert.Contains(t, fields["advice"], wantAdvice)
		})
	}
}

func TestLogOIDCRejection_IgnoresOtherErrors(t *testing.T) {
	logger, logs := observedLogger()
	c := &Client{logger: logger}

	c.LogOIDCRejection(nil)
	c.LogOIDCRejection(errors.New("network down"))
	c.LogOIDCRejection(&sdk.KeeperHTTPError{StatusCode: 403, Message: "Signature is invalid"})
	var nilClient *Client
	nilClient.LogOIDCRejection(&sdk.OidcRequestError{Err: &sdk.KeeperHTTPError{StatusCode: 403}})

	assert.Zero(t, logs.Len())
}

// The production zap config attaches a stack trace to error-level lines. The advice is a
// warning, so it carries none.
func TestLogOIDCRejection_NoStackTrace(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	c := &Client{logger: zap.New(core, zap.AddStacktrace(zapcore.ErrorLevel))}

	c.LogOIDCRejection(&sdk.OidcRequestError{Err: &sdk.KeeperHTTPError{StatusCode: 403, Message: "Token is invalid"}})

	require.Equal(t, 1, logs.Len())
	assert.Empty(t, logs.All()[0].Stack)
}

func TestIsOIDCRejection(t *testing.T) {
	rejection := func(status int, message string) error {
		return fmt.Errorf("failed to get secrets: POST Error: %w", &sdk.OidcRequestError{
			TokenSource: "ClientOptions.OidcTokenFunc",
			Err:         &sdk.KeeperHTTPError{StatusCode: status, ResultCode: "access_denied", Message: message},
		})
	}
	assert.True(t, IsOIDCRejection(rejection(403, "Token is invalid")))
	assert.True(t, IsOIDCRejection(rejection(401, "Token is invalid")))
	assert.False(t, IsOIDCRejection(rejection(500, "Unable to verify token")), "5xx can be transient (KSM-2094)")
	assert.False(t, IsOIDCRejection(rejection(503, "")))
	assert.False(t, IsOIDCRejection(&sdk.OidcRequestError{TokenSource: "x"}))
	assert.False(t, IsOIDCRejection(&sdk.KeeperHTTPError{StatusCode: 403}), "a key-pair client's 403 is not a federated rejection")
	assert.False(t, IsOIDCRejection(errors.New("dial tcp: i/o timeout")))
	assert.False(t, IsOIDCRejection(nil))
}

// End to end against a local stand-in for the Keeper API: the token is read from the file,
// sent only encrypted, and a rejection is logged with advice and without the token. The SDK
// always connects to port 443 of the configured host, so this needs to bind 127.0.0.1:443
// (root in the Docker test container) and is skipped where that is not allowed.
func TestClient_OIDCRejectionLoggedWithoutToken(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:443")
	if err != nil {
		t.Skipf("cannot bind 127.0.0.1:443: %v", err)
	}
	var mu sync.Mutex
	var authHeaders []string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"result_code":"access_denied","message":"Token is invalid"}`))
	}))
	_ = srv.Listener.Close()
	srv.Listener = listener
	srv.StartTLS()
	defer srv.Close()
	t.Setenv("KSM_SKIP_VERIFY", "true")

	logger, logs := observedLogger()
	client, err := NewClient(context.Background(), Config{
		ConfigJSON: strings.Replace(federatedConfig, "keepersecurity.com", "127.0.0.1", 1),
		AuthMethod: AuthMethodOIDC,
		OIDCConfig: &OIDCConfig{
			TokenPath: writeToken(t, fakeToken),
			Audience:  "https://127.0.0.1",
			Subject:   "system:serviceaccount:team-a:app-sa",
		},
		Logger: logger,
	})
	require.NoError(t, err)

	_, err = client.GetSecret(context.Background(), "db")

	require.Error(t, err)
	var rejection *sdk.OidcRequestError
	require.True(t, errors.As(err, &rejection), "got %v", err)
	assert.True(t, IsOIDCRejection(err))
	assert.NotContains(t, err.Error(), "TOKENMARKER")
	assert.Zero(t, logs.FilterMessage("Keeper rejected the federated (OIDC) request").Len(),
		"the client itself does not log the rejection; the caller logs once per failed fetch")
	client.LogOIDCRejection(err)

	mu.Lock()
	require.NotEmpty(t, authHeaders)
	for _, h := range authHeaders {
		assert.True(t, strings.HasPrefix(h, "EncryptedBearer "), "Authorization header %q", h)
		assert.NotContains(t, h, "TOKENMARKER")
	}
	mu.Unlock()

	entries := logs.FilterMessage("Keeper rejected the federated (OIDC) request").All()
	require.Len(t, entries, 1)
	assert.Contains(t, entries[0].ContextMap()["advice"], "system:serviceaccount:team-a:app-sa")
	assert.NotContains(t, allLogText(logs), "TOKENMARKER")
	assert.NotContains(t, allLogText(logs), fakeToken)
}
