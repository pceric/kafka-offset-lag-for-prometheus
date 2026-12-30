package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// setTLSFlags points the TLS flag globals at the given files for one test.
func setTLSFlags(t *testing.T, cert, key, ca string) {
	t.Helper()
	oldCert, oldKey, oldCA := *certFile, *keyFile, *caFile
	*certFile, *keyFile, *caFile = cert, key, ca
	t.Cleanup(func() { *certFile, *keyFile, *caFile = oldCert, oldKey, oldCA })
}

// writeSelfSigned writes a throwaway self-signed certificate and key to dir
// and returns their paths. The certificate doubles as a CA bundle.
func writeSelfSigned(t *testing.T, dir string) (certPath, keyPath string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

// A CA file on its own (verify the broker against a private CA, no client
// certificate) must end up in RootCAs instead of being silently ignored.
func TestCreateTLSConfigurationCAOnly(t *testing.T) {
	certPath, _ := writeSelfSigned(t, t.TempDir())
	setTLSFlags(t, "", "", certPath)

	cfg := createTLSConfiguration()
	if cfg.RootCAs == nil {
		t.Error("CA-only config: RootCAs is nil, the CA file was ignored")
	}
	if len(cfg.Certificates) != 0 {
		t.Errorf("CA-only config: want no client certificates, got %d", len(cfg.Certificates))
	}
}

// A client certificate/key pair on its own (mTLS against a broker whose
// certificate chains to a public CA) must be loaded.
func TestCreateTLSConfigurationClientCertOnly(t *testing.T) {
	certPath, keyPath := writeSelfSigned(t, t.TempDir())
	setTLSFlags(t, certPath, keyPath, "")

	cfg := createTLSConfiguration()
	if len(cfg.Certificates) != 1 {
		t.Errorf("client-cert-only config: want 1 certificate, got %d", len(cfg.Certificates))
	}
	if cfg.RootCAs != nil {
		t.Error("client-cert-only config: RootCAs should stay nil (system roots)")
	}
}

func TestCreateTLSConfigurationNone(t *testing.T) {
	setTLSFlags(t, "", "", "")

	cfg := createTLSConfiguration()
	if cfg.RootCAs != nil || len(cfg.Certificates) != 0 {
		t.Error("empty config: want no RootCAs and no certificates")
	}
}
