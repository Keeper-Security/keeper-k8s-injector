package customca

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/keeper-security/keeper-k8s-injector/pkg/ksm"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const (
	sdkTestChildEnv = "CA_SDK_TEST_CHILD"
	// sdkTestHost is the Keeper hostname in the test config. The SDK always connects to port
	// 443 and Go never proxies localhost, so the SDK reaches the test server through a local
	// CONNECT proxy (HTTPS_PROXY) that forwards this name to it.
	sdkTestHost = "keeper.test"
)

// TestTrust_KSMSDK checks the custom CA against the real KSM Go SDK, not a stand-in for its
// transport: a regression in how the SDK builds its HTTP client (as in SDK 1.7.0, which made
// 0.12.2 ignore the custom CA) fails this test on the dependency bump that introduces it.
// The SDK talks to a local TLS server signed by a test CA; no network or Keeper account is used.
func TestTrust_KSMSDK(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("SSL_CERT_DIR is how Go loads system roots on Linux, where the sidecar and webhook run")
	}
	if mode := os.Getenv(sdkTestChildEnv); mode != "" {
		runSDKTestChild(t, mode)
		return
	}

	caPEM, serverCert := newTestCA(t)
	var hits atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/rest/sm/v1/") {
			hits.Add(1)
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"result_code":"access_denied","message":"test server"}`))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{serverCert}}
	srv.StartTLS()
	defer srv.Close()

	proxy := httptest.NewServer(connectProxy(t, strings.TrimPrefix(srv.URL, "https://")))
	defer proxy.Close()

	caPath := filepath.Join(t.TempDir(), "keeper-ca.crt")
	require.NoError(t, os.WriteFile(caPath, caPEM, 0o600))
	ksmConfig := fakeKSMConfig(t, sdkTestHost)

	run := func(mode string) string {
		cmd := exec.Command(os.Args[0], "-test.run=^TestTrust_KSMSDK$", "-test.v")
		cmd.Env = append(os.Environ(), sdkTestChildEnv+"="+mode, "CA_TEST_PATH="+caPath,
			"HTTPS_PROXY="+proxy.URL, "https_proxy="+proxy.URL, "NO_PROXY=", "no_proxy=", "CA_TEST_KSM_CONFIG="+ksmConfig)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "child failed:\n%s", out)
		return string(out)
	}

	t.Run("trust", func(t *testing.T) {
		before := hits.Load()
		out := run("trust")
		require.NotContains(t, out, "x509", "the SDK did not trust the custom CA:\n%s", out)
		require.Greater(t, hits.Load(), before, "the SDK request never reached the test server:\n%s", out)
	})
	t.Run("control", func(t *testing.T) {
		before := hits.Load()
		out := run("control")
		require.Contains(t, out, "x509", "without the custom CA the SDK must reject the test server:\n%s", out)
		require.Equal(t, before, hits.Load())
	})
}

func runSDKTestChild(t *testing.T, mode string) {
	if mode == "trust" {
		require.NoError(t, Trust(zap.NewNop(), os.Getenv("CA_TEST_PATH")))
	}
	client, err := ksm.NewClient(context.Background(), ksm.Config{ConfigJSON: os.Getenv("CA_TEST_KSM_CONFIG")})
	require.NoError(t, err)
	_, err = client.ListSecrets(context.Background())
	// The test server always answers 403, so an error is expected either way; what matters
	// is whether it is a TLS error. The parent inspects this line.
	fmt.Printf("SDK_RESULT: %v\n", err)
}

// fakeKSMConfig returns a KSM config with throwaway keys whose hostname is the test server.
// The SDK signs requests with the private key, so it must be a real P-256 key.
func fakeKSMConfig(t *testing.T, hostname string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	appKey := make([]byte, 32)
	_, err = rand.Read(appKey)
	require.NoError(t, err)
	cfg, err := json.Marshal(map[string]string{
		"hostname":          hostname,
		"clientId":          base64.StdEncoding.EncodeToString([]byte("customca-sdk-test-client")),
		"privateKey":        base64.StdEncoding.EncodeToString(der),
		"appKey":            base64.StdEncoding.EncodeToString(appKey),
		"serverPublicKeyId": "10",
	})
	require.NoError(t, err)
	return string(cfg)
}

// connectProxy forwards every CONNECT tunnel to target, whatever host the client asked for.
func connectProxy(t *testing.T, target string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
			return
		}
		upstream, err := net.Dial("tcp", target)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			_ = upstream.Close()
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		client, _, err := hj.Hijack()
		if err != nil {
			_ = upstream.Close()
			return
		}
		_, _ = client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		go func() { _, _ = io.Copy(upstream, client); _ = upstream.Close() }()
		go func() { _, _ = io.Copy(client, upstream); _ = client.Close() }()
	})
}
