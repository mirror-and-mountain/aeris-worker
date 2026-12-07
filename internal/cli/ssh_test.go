package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

func TestSSHCLIUsesAuthenticatedPublicKeys(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "public.pub")
	if err := os.WriteFile(keyFile, []byte("public-key\n"), 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PUT" || r.URL.Path != "/v1/sites/example/ssh" || r.Header.Get("Authorization") != "Bearer "+strings.Repeat("x", 32) {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var req sites.SSHRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Port != 12345 || len(req.PublicKeys) != 1 || req.PublicKeys[0] != "public-key" {
			t.Errorf("invalid SSH request: %#v %v", req, err)
		}
		_, _ = w.Write([]byte(`{"enabled":true}`))
	}))
	defer server.Close()
	t.Setenv("AERIS_WORKER_URL", server.URL)
	t.Setenv("AERIS_API_TOKEN", strings.Repeat("x", 32))
	var out, errOut bytes.Buffer
	if code := runSite(context.Background(), []string{"ssh", "enable", "example", "--key-file", keyFile, "--port", "12345"}, nil, &out, &errOut); code != 0 {
		t.Fatalf("enable = %d: %s", code, errOut.String())
	}
}
