package cli

import (
	"bytes"
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkerClientVerifiesServerCertificate(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+strings.Repeat("a", 32) {
			t.Error("missing bearer authentication")
		}
		w.Write([]byte("[]"))
	}))
	defer server.Close()
	t.Setenv("AERIS_WORKER_URL", server.URL)
	t.Setenv("AERIS_API_TOKEN", strings.Repeat("a", 32))
	t.Setenv("AERIS_API_TOKEN_FILE", "")
	t.Setenv("AERIS_WORKER_CA_CERT", "")
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"site", "list"}, &stdout, &stderr); code == 0 {
		t.Fatal("accepted an untrusted server certificate")
	}
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AERIS_WORKER_CA_CERT", ca)
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"site", "list"}, &stdout, &stderr); code != 0 || stdout.String() != "[]" {
		t.Fatalf("trusted request = %d, %s", code, stderr.String())
	}
}

func TestTokenFileAndConflictingConfiguration(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(strings.Repeat("a", 32)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AERIS_API_TOKEN", "")
	t.Setenv("AERIS_API_TOKEN_FILE", file)
	if token, err := apiToken(); err != nil || token != strings.Repeat("a", 32) {
		t.Fatalf("token file: %v", err)
	}
	t.Setenv("AERIS_API_TOKEN", strings.Repeat("b", 32))
	if _, err := apiToken(); err == nil {
		t.Fatal("accepted conflicting token sources")
	}
}
