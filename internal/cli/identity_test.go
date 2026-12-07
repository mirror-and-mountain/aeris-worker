package cli

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

func identityTestCertificates(t *testing.T, expired bool) (string, string, string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ca := &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano()), Subject: pkix.Name{CommonName: "Renewal test CA"},
		NotBefore: now.Add(-24 * time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano() + 1), Subject: pkix.Name{CommonName: "worker.example.test"},
		DNSNames: []string{"worker.example.test"}, NotBefore: now.Add(-12 * time.Hour), NotAfter: now.Add(12 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	if expired {
		leaf.NotAfter = now.Add(-time.Hour)
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})),
		string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}))
}

func identityTestFixture(t *testing.T, expired bool) (string, string, identityRenewal) {
	t.Helper()
	root := localTestDir(t)
	credentials := filepath.Join(root, "credentials")
	if err := os.Mkdir(credentials, 0700); err != nil {
		t.Fatal(err)
	}
	oldCA, oldCert, oldKey := identityTestCertificates(t, expired)
	for name, value := range map[string]string{"ca.crt": oldCA, "worker.crt": oldCert, "worker.key": oldKey, "token": "unchanged-private-token\n"} {
		writeTestFile(t, filepath.Join(credentials, name), value, 0600)
	}
	ca, cert, key := identityTestCertificates(t, false)
	hash := sha256.Sum256([]byte(oldCA))
	return root, credentials, identityRenewal{
		Kind: "aeris-worker-identity-renewal", Version: 1, ID: "test-renewal",
		WorkerURL: "https://worker.example.test:8081", PreviousCASHA256: hex.EncodeToString(hash[:]),
		ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339), CACert: ca, ServerCert: cert, ServerKey: key,
	}
}

func writeIdentityTestBundle(t *testing.T, path string, bundle identityRenewal) string {
	t.Helper()
	value, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, string(value), 0600)
	hash := sha256.Sum256(value)
	return hex.EncodeToString(hash[:])
}

func TestIdentityRenewalReplacesExpiredIdentityAndCanRollBack(t *testing.T) {
	root, credentials, bundle := identityTestFixture(t, true)
	bundlePath := filepath.Join(root, "renewal.json")
	hash := writeIdentityTestBundle(t, bundlePath, bundle)
	parsed, err := readIdentityRenewal(bundlePath, hash, credentials)
	if err != nil {
		t.Fatal(err)
	}
	oldCA, err := os.ReadFile(filepath.Join(credentials, "ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := applyIdentityRenewal(credentials, parsed, os.Rename); err != nil {
		t.Fatal(err)
	}
	if err := checkIdentityDirectory(credentials); err != nil {
		t.Fatal(err)
	}
	currentCA, _ := os.ReadFile(filepath.Join(credentials, "ca.crt"))
	token, _ := os.ReadFile(filepath.Join(credentials, "token"))
	if string(currentCA) != bundle.CACert || string(token) != "unchanged-private-token\n" {
		t.Fatal("new identity not installed or token changed")
	}
	if _, err := readIdentityRenewal(bundlePath, hash, credentials); err == nil {
		t.Fatal("accepted replay against a different current CA")
	}
	if err := applyIdentityRenewal(credentials, parsed, os.Rename); err == nil {
		t.Fatal("overwrote the retained previous identity")
	}
	if err := swapIdentityDirectories(credentials); err != nil {
		t.Fatal(err)
	}
	restored, _ := os.ReadFile(filepath.Join(credentials, "ca.crt"))
	if !bytes.Equal(restored, oldCA) {
		t.Fatal("rollback did not restore old identity")
	}
	if err := removeIdentityDirectory(credentials + previousIdentitySuffix); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(credentials + previousIdentitySuffix); !os.IsNotExist(err) {
		t.Fatalf("finalization did not remove retained files: %v", err)
	}
}

func TestIdentityRenewalRejectsUnsafeBundlesBeforeChangingCredentials(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*identityRenewal)
	}{
		{"expired", func(b *identityRenewal) { b.ExpiresAt = time.Now().Add(-time.Minute).Format(time.RFC3339) }},
		{"wrong CA binding", func(b *identityRenewal) { b.PreviousCASHA256 = strings.Repeat("0", 64) }},
		{"wrong endpoint", func(b *identityRenewal) { b.WorkerURL = "https://other.example.test:8081" }},
		{"invalid key", func(b *identityRenewal) { b.ServerKey = "not a key" }},
		{"wrong CA", func(b *identityRenewal) {
			b.CACert, _, _ = identityTestCertificates(t, false)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, credentials, bundle := identityTestFixture(t, false)
			test.change(&bundle)
			path := filepath.Join(root, "renewal.json")
			hash := writeIdentityTestBundle(t, path, bundle)
			if _, err := readIdentityRenewal(path, hash, credentials); err == nil {
				t.Fatal("accepted unsafe renewal")
			}
			if _, err := os.Stat(credentials + previousIdentitySuffix); !os.IsNotExist(err) {
				t.Fatal("invalid bundle changed credentials")
			}
		})
	}
	root, credentials, bundle := identityTestFixture(t, false)
	path := filepath.Join(root, "renewal.json")
	hash := writeIdentityTestBundle(t, path, bundle)
	if _, err := readIdentityRenewal(path, strings.Repeat("0", 64), credentials); err == nil {
		t.Fatal("accepted wrong trusted SHA")
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readIdentityRenewal(path, hash, credentials); err == nil {
		t.Fatal("accepted public private key file")
	}
}

func TestIdentityRenewalRestoresOriginalDirectoryOnInstallFailure(t *testing.T) {
	_, credentials, bundle := identityTestFixture(t, false)
	calls := 0
	err := applyIdentityRenewal(credentials, bundle, func(from, to string) error {
		calls++
		if calls == 2 {
			return errors.New("injected replacement failure")
		}
		return os.Rename(from, to)
	})
	if err == nil || !strings.Contains(err.Error(), "previous identity restored") || calls != 3 {
		t.Fatalf("failure did not restore old credentials: %v (%d calls)", err, calls)
	}
	if err := checkIdentityDirectory(credentials); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(credentials + previousIdentitySuffix); !os.IsNotExist(err) {
		t.Fatal("rollback files left ambiguous")
	}
}

func TestIdentityRenewalRequiresStoppedWorker(t *testing.T) {
	root, credentials, _ := identityTestFixture(t, false)
	data := filepath.Join(root, "data")
	if err := os.Mkdir(data, 0700); err != nil {
		t.Fatal(err)
	}

	lease, err := sites.AcquireWorkerDataLock(data)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	var output bytes.Buffer
	if code := runRenewIdentity(context.Background(), []string{"--rollback", "--credentials-dir", credentials, "--data-dir", data, "--listen", "127.0.0.1:8081"},
		strings.NewReader("rollback identity "+credentials+"\n"), &output, &output); code != 1 {
		t.Fatalf("active worker allowed maintenance: %d %s", code, &output)
	}
	if !strings.Contains(output.String(), "stop the API process") {
		t.Fatal(output.String())
	}
}

func TestIdentityRollbackRecoversInterruptedDirectoryReplacement(t *testing.T) {
	root, credentials, _ := identityTestFixture(t, false)
	data := filepath.Join(root, "data")
	if err := os.Mkdir(data, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(credentials, credentials+previousIdentitySuffix); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if code := runRenewIdentity(context.Background(), []string{"--rollback", "--credentials-dir", credentials, "--data-dir", data, "--listen", "127.0.0.1:8081"},
		strings.NewReader("rollback identity "+credentials+"\n"), &output, &output); code != 0 {
		t.Fatalf("interrupted replacement could not be recovered: %d %s", code, &output)
	}
	if err := checkIdentityDirectory(credentials); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(credentials + previousIdentitySuffix); !os.IsNotExist(err) {
		t.Fatal("interrupted previous identity was not restored")
	}
}
