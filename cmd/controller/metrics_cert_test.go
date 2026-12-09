package main

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	certutil "k8s.io/client-go/util/cert"
)

func leafCommonName(t *testing.T, c *tls.Certificate) string {
	t.Helper()
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return leaf.Subject.CommonName
}

func writePair(t *testing.T, dir, host string) {
	t.Helper()
	certPEM, keyPEM, err := certutil.GenerateSelfSignedCertKey(host, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.crt"), certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.key"), keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The metrics endpoint serves a self-signed certificate until the serving
// Secret is provisioned, then the provisioned (and later rotated) pair, and
// fails the handshake for an unusable pair instead of hiding it.
func TestMetricsCertificate(t *testing.T) {
	dir := t.TempDir()
	get, err := metricsCertificate(logr.Discard(), dir, "tls.crt", "tls.key", "metrics.fallback")
	if err != nil {
		t.Fatal(err)
	}

	cert, err := get(nil)
	if err != nil {
		t.Fatalf("missing certificate files: %v, want the self-signed fallback", err)
	}
	if cn := leafCommonName(t, cert); !strings.HasPrefix(cn, "metrics.fallback") {
		t.Errorf("fallback CN = %q, want it issued for metrics.fallback", cn)
	}

	writePair(t, dir, "issued.example")
	if cert, err = get(nil); err != nil || !strings.HasPrefix(leafCommonName(t, cert), "issued.example") {
		t.Fatalf("provisioned certificate not served: %v", err)
	}

	writePair(t, dir, "rotated.example")
	if cert, err = get(nil); err != nil || !strings.HasPrefix(leafCommonName(t, cert), "rotated.example") {
		t.Fatalf("rotated certificate not served: %v", err)
	}

	otherCert, _, err := certutil.GenerateSelfSignedCertKey("other.example", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.crt"), otherCert, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := get(nil); err == nil {
		t.Fatal("a key that does not match its certificate must fail the handshake")
	}
}
