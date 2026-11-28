package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Go loads the system root pool once per process, so the trust checks run in a child process
// (this test binary re-executed with CA_TEST_CHILD set).
const caTestChildEnv = "CA_TEST_CHILD"

// TestTrustCustomCA_FreshTransport is the regression test for the custom CA being ignored by
// clients that build their own http.Transport (the KSM Go SDK does since 1.7.0).
func TestTrustCustomCA_FreshTransport(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("SSL_CERT_DIR is how Go loads system roots on Linux, where the sidecar runs")
	}
	if os.Getenv(caTestChildEnv) != "" {
		runCATestChild(t)
		return
	}

	caPEM, serverCert := newTestCA(t)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{serverCert}}
	srv.StartTLS()
	defer srv.Close()

	caPath := filepath.Join(t.TempDir(), "keeper-ca.crt")
	require.NoError(t, os.WriteFile(caPath, caPEM, 0o600))

	for _, tc := range []struct {
		mode     string
		wantFail bool
	}{
		{mode: "trust", wantFail: false},   // with the custom CA trusted, a fresh transport connects
		{mode: "control", wantFail: true}, // without it, the same request fails: the test server is untrusted
	} {
		t.Run(tc.mode, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestTrustCustomCA_FreshTransport$", "-test.v")
			cmd.Env = append(os.Environ(), caTestChildEnv+"="+tc.mode, "CA_TEST_PATH="+caPath, "CA_TEST_URL="+srv.URL)
			out, err := cmd.CombinedOutput()
			if tc.wantFail {
				require.Error(t, err, "control request unexpectedly succeeded:\n%s", out)
				require.Contains(t, string(out), "x509")
				return
			}
			require.NoError(t, err, "child failed:\n%s", out)
		})
	}
}

func runCATestChild(t *testing.T) {
	if os.Getenv(caTestChildEnv) == "trust" {
		require.NoError(t, trustCustomCA(zap.NewNop(), os.Getenv("CA_TEST_PATH")))
	}
	// Same shape as the transport the KSM Go SDK builds for each request: no TLS config of its own.
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}, Timeout: 10 * time.Second}
	resp, err := client.Get(os.Getenv("CA_TEST_URL"))
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestTrustCustomCA_MissingFileIsNotAnError(t *testing.T) {
	require.NoError(t, trustCustomCA(zap.NewNop(), filepath.Join(t.TempDir(), "absent.crt")))
}

func TestTrustCustomCA_RejectsInvalidPEM(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keeper-ca.crt")
	require.NoError(t, os.WriteFile(path, []byte("not a certificate"), 0o600))
	require.ErrorContains(t, trustCustomCA(zap.NewNop(), path), "no PEM certificates")
}

// newTestCA returns a CA certificate (PEM) and a server certificate for 127.0.0.1 signed by it.
func newTestCA(t *testing.T) ([]byte, tls.Certificate) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "keeper-injector test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	require.NoError(t, err)

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		tls.Certificate{Certificate: [][]byte{srvDER}, PrivateKey: srvKey}
}
