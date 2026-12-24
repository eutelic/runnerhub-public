package docker

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"
)

const (
	registryMirrorCertLifetime = 10 * 365 * 24 * time.Hour
	registryMirrorCertRenewal  = 30 * 24 * time.Hour
)

// ensureRegistryMirrorFiles writes the registry config and, unless a usable
// one exists, a new certificate. It returns the CA certificate.
//
// The mirror needs TLS because every container on the default bridge can spoof
// addresses there. Without it, one job could answer another job's image pulls.
func ensureRegistryMirrorFiles(dir string, now time.Time) ([]byte, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := writeRegistryMirrorFile(dir, "config.yml", []byte(registryMirrorYAML)); err != nil {
		return nil, err
	}
	if ca, err := loadRegistryMirrorCA(dir, now); err == nil {
		return ca, nil
	}
	ca, cert, key, err := newRegistryMirrorCertificate(now)
	if err != nil {
		return nil, err
	}
	return ca, errors.Join(
		writeRegistryMirrorFile(dir, "tls.key", key),
		writeRegistryMirrorFile(dir, "tls.crt", cert),
		writeRegistryMirrorFile(dir, "ca.crt", ca),
	)
}

// The registry runs without capabilities, so it needs the read bit even as
// root. The 0700 directory keeps the files private on the host.
func writeRegistryMirrorFile(dir, name string, data []byte) error {
	path := filepath.Join(dir, name)
	if old, err := os.ReadFile(path); err != nil || !bytes.Equal(old, data) {
		if err := os.WriteFile(path, data, 0o644); err != nil {
			return err
		}
	}
	return os.Chmod(path, 0o644)
}

func loadRegistryMirrorCA(dir string, now time.Time) ([]byte, error) {
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		return nil, err
	}
	ca, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, err
	}
	// Accept exactly the one certificate that issued the leaf. Anything added
	// to the file would otherwise be trusted by every worker's Docker daemon.
	block, _ := pem.Decode(ca)
	if block == nil || !bytes.Equal(pem.EncodeToMemory(block), ca) {
		return nil, errors.New("CA file does not hold exactly one certificate")
	}
	issuer, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	if err := leaf.CheckSignatureFrom(issuer); err != nil {
		return nil, fmt.Errorf("CA did not issue the mirror certificate: %w", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(issuer)
	_, err = leaf.Verify(x509.VerifyOptions{DNSName: registryMirrorHost, Roots: roots, CurrentTime: now.Add(registryMirrorCertRenewal)})
	return ca, err
}

// newRegistryMirrorCertificate issues one leaf from a throwaway CA. The CA is
// name-constrained and its key is never stored, so trusting it gives no one a
// way to impersonate another host.
func newRegistryMirrorCertificate(now time.Time) (ca, cert, key []byte, err error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return nil, nil, nil, err
	}
	notBefore, notAfter := now.Add(-24*time.Hour), now.Add(registryMirrorCertLifetime)
	caTemplate := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "RunnerHub registry mirror CA"},
		NotBefore: notBefore, NotAfter: notAfter,
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign,
		PermittedDNSDomainsCritical: true, PermittedDNSDomains: []string{registryMirrorHost},
		// A permitted name also allows its subdomains, and DNS rules do not cover IPs.
		ExcludedDNSDomains: []string{"." + registryMirrorHost},
		ExcludedIPRanges:   []*net.IPNet{{IP: net.IPv4zero.To4(), Mask: net.CIDRMask(0, 32)}, {IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)}},
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, err
	}
	leafTemplate := &x509.Certificate{
		SerialNumber: new(big.Int).Add(serial, big.NewInt(1)), Subject: pkix.Name{CommonName: registryMirrorHost},
		NotBefore: notBefore, NotAfter: notAfter,
		DNSNames: []string{registryMirrorHost}, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caTemplate, &leafKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		return nil, nil, nil, err
	}
	encode := func(kind string, der []byte) []byte {
		return pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der})
	}
	return encode("CERTIFICATE", caDER), encode("CERTIFICATE", leafDER), encode("PRIVATE KEY", keyDER), nil
}
