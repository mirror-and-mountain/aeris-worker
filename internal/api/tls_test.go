package api

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func testCertificate(t *testing.T, name string, parent *x509.Certificate, signer ed25519.PrivateKey, client bool) (string, string, *x509.Certificate, ed25519.PrivateKey) {
	t.Helper()
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature,
		DNSNames: []string{name}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if parent == nil {
		template.IsCA = true
		template.KeyUsage |= x509.KeyUsageCertSign
		template.ExtKeyUsage = nil
		parent, signer = template, key
	}
	if client {
		template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, public, signer)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}), 0600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile, certificate, key
}

func TestServerTLSRejectsPlaintextNetworkListeners(t *testing.T) {
	for _, address := range []string{":8081", "0.0.0.0:8081", "[::]:8081", "192.0.2.1:8081", "localhost:8081"} {
		if _, err := ServerTLS(address, "", "", ""); err == nil {
			t.Fatalf("allowed plaintext listener %s", address)
		}
	}
	for _, address := range []string{"127.0.0.1:8081", "[::1]:8081"} {
		if config, err := ServerTLS(address, "", "", ""); err != nil || config != nil {
			t.Fatalf("loopback listener = %v, %v", config, err)
		}
	}
	if _, err := ServerTLS(":8081", "missing.pem", "", ""); err == nil {
		t.Fatal("accepted incomplete TLS configuration")
	}
}

func TestMutualTLSRequiresTrustedClientAndBearerToken(t *testing.T) {
	caFile, _, ca, caKey := testCertificate(t, "CA", nil, nil, false)
	serverCert, serverKey, _, _ := testCertificate(t, "worker.test", ca, caKey, false)
	clientCert, clientKey, _, _ := testCertificate(t, "portal", ca, caKey, true)
	config, err := ServerTLS(":8081", serverCert, serverKey, caFile)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(NewHandler("test-token", nil))
	server.TLS = config
	server.StartTLS()
	defer server.Close()
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	identity, err := tls.LoadX509KeyPair(clientCert, clientKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		identity []tls.Certificate
		token    string
		status   int
	}{
		{"missing client", nil, "test-token", 0},
		{"missing token", []tls.Certificate{identity}, "", http.StatusUnauthorized},
		{"authenticated", []tls.Certificate{identity}, "test-token", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "worker.test", Certificates: tc.identity, MinVersion: tls.VersionTLS12}}
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
			request, err := http.NewRequest(http.MethodGet, server.URL+"/v1/worker", nil)
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Authorization", "Bearer "+tc.token)
			response, err := client.Do(request)
			if tc.status == 0 {
				if err == nil {
					response.Body.Close()
					t.Fatal("accepted missing client certificate")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			if response.StatusCode != tc.status {
				t.Fatalf("status = %d, want %d", response.StatusCode, tc.status)
			}
		})
	}
}
