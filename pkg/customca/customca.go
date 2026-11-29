// Package customca makes a process trust a custom CA certificate, for corporate proxies and SSL
// inspection (Zscaler, Palo Alto, Cisco Umbrella, ...).
package customca

import (
	"crypto/x509"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.uber.org/zap"
)

// defaultLinuxCertDirs are the directories Go reads system certificates from on Linux. Setting
// SSL_CERT_DIR replaces this list, so they are kept alongside the custom CA's directory.
var defaultLinuxCertDirs = []string{"/etc/ssl/certs", "/etc/pki/tls/certs"}

// Trust adds the CA certificate at path to the process's system root pool, so every
// TLS client that relies on the system roots trusts it. That includes clients that build their
// own http.Transport, as the KSM Go SDK does since 1.7.0, which is why replacing
// http.DefaultTransport is not enough. Go loads the system roots once, on first use, from the
// default bundle plus SSL_CERT_DIR, so this must run before anything makes a TLS connection.
// A missing file is not an error: no custom CA is configured.
func Trust(logger *zap.Logger, path string) error {
	certPEM, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read custom CA certificate %s: %w", path, err)
	}
	if !x509.NewCertPool().AppendCertsFromPEM(certPEM) {
		return fmt.Errorf("custom CA certificate %s contains no PEM certificates", path)
	}

	logger.Info("loading custom CA certificate", zap.String("path", path))

	dirs := []string{filepath.Dir(path)}
	if existing := os.Getenv("SSL_CERT_DIR"); existing != "" {
		dirs = append(dirs, existing)
	} else {
		dirs = append(dirs, defaultLinuxCertDirs...)
	}
	if err := os.Setenv("SSL_CERT_DIR", strings.Join(dirs, ":")); err != nil {
		return fmt.Errorf("set SSL_CERT_DIR: %w", err)
	}
	if _, err := x509.SystemCertPool(); err != nil {
		return fmt.Errorf("load system certificate pool: %w", err)
	}

	logger.Info("custom CA certificate loaded successfully")
	return nil
}
