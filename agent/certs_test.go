package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"testing"
	"time"
)

func TestEnsureCertificateGeneratesAndReuses(t *testing.T) {
	dir := t.TempDir()

	first, err := ensureCertificate(dir, "testhost")
	if err != nil {
		t.Fatalf("ensureCertificate: %v", err)
	}
	leaf := first.Leaf
	if leaf == nil {
		t.Fatal("certificate leaf was not parsed")
	}

	info, err := os.Stat(filepath.Join(dir, "agent.key"))
	if err != nil {
		t.Fatalf("stat key: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("key file mode = %o, want 600", perm)
	}

	keyPEM, err := os.ReadFile(filepath.Join(dir, "agent.key"))
	if err != nil {
		t.Fatalf("read key: %v", err)
	}
	block, _ := pem.Decode(keyPEM)
	if block == nil || block.Type != "PRIVATE KEY" {
		t.Fatalf("key PEM type = %v, want PRIVATE KEY", block)
	}

	key, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		t.Fatalf("public key type = %T, want *ecdsa.PublicKey", leaf.PublicKey)
	}
	if key.Curve != elliptic.P256() {
		t.Errorf("curve = %v, want P-256", key.Curve.Params().Name)
	}

	if leaf.SerialNumber == nil || leaf.SerialNumber.Sign() == 0 {
		t.Error("serial number is zero")
	} else if leaf.SerialNumber.BitLen() > 128 {
		t.Errorf("serial number has %d bits, want <= 128", leaf.SerialNumber.BitLen())
	}

	if leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		t.Error("certificate is missing KeyUsageDigitalSignature")
	}
	if leaf.KeyUsage&x509.KeyUsageKeyEncipherment != 0 {
		t.Error("certificate must not set KeyUsageKeyEncipherment for an ECDSA key")
	}
	if !reflect.DeepEqual(leaf.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}) {
		t.Errorf("ExtKeyUsage = %v, want [ServerAuth]", leaf.ExtKeyUsage)
	}

	wantDNS := map[string]bool{"testhost": false, "localhost": false}
	for _, name := range leaf.DNSNames {
		if _, ok := wantDNS[name]; ok {
			wantDNS[name] = true
		}
	}
	for name, found := range wantDNS {
		if !found {
			t.Errorf("certificate is missing DNS SAN %q (has %v)", name, leaf.DNSNames)
		}
	}
	foundLoopback := false
	for _, ip := range leaf.IPAddresses {
		if ip.Equal([]byte{127, 0, 0, 1}) {
			foundLoopback = true
		}
	}
	if !foundLoopback {
		t.Errorf("certificate is missing 127.0.0.1 SAN (has %v)", leaf.IPAddresses)
	}

	now := time.Now()
	if leaf.NotBefore.After(now) {
		t.Errorf("NotBefore %v is after now", leaf.NotBefore)
	}
	if leaf.NotAfter.Before(now.Add(9 * 365 * 24 * time.Hour)) {
		t.Errorf("NotAfter %v is less than 9 years from now", leaf.NotAfter)
	}
	if got := leaf.NotAfter.Sub(leaf.NotBefore); got != certificateLifetime+time.Hour {
		t.Errorf("validity = %v, want %v", got, certificateLifetime+time.Hour)
	}

	fpPattern := regexp.MustCompile(`^([0-9A-F]{2}:){31}[0-9A-F]{2}$`)
	if fp := certificateFingerprint(leaf); !fpPattern.MatchString(fp) {
		t.Errorf("fingerprint %q does not match AB:CD:... format", fp)
	}

	second, err := ensureCertificate(dir, "testhost")
	if err != nil {
		t.Fatalf("second ensureCertificate: %v", err)
	}
	if got, want := certificateFingerprint(second.Leaf), certificateFingerprint(first.Leaf); got != want {
		t.Errorf("certificate was regenerated: fingerprint %q != %q", got, want)
	}
}

func TestEnsureCertificateCreatesPrivateDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "certs")
	if _, err := ensureCertificate(dir, "testhost"); err != nil {
		t.Fatalf("ensureCertificate: %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("cert dir mode = %o, want 700", perm)
	}
}
