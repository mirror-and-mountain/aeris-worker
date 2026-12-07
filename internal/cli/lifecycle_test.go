package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

func TestSiteCreatePassesPublicURL(t *testing.T) {
	var received sites.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"slug":"example","status":"provisioning"}`))
	}))
	defer server.Close()
	t.Setenv("AERIS_WORKER_URL", server.URL)
	t.Setenv("AERIS_API_TOKEN", strings.Repeat("x", 32))
	var out, errOut bytes.Buffer
	resources, err := json.Marshal(sites.DefaultAllocation("development"))
	if err != nil {
		t.Fatal(err)
	}
	code := runSite(context.Background(), []string{"create", "--slug", "example", "--public-url", "https://site.example.test", "--resources-json", string(resources), "--password-stdin"}, strings.NewReader("temporary-password"), &out, &errOut)
	if code != 0 || received.PublicURL != "https://site.example.test" {
		t.Fatalf("create = %d, URL = %q, stderr = %s", code, received.PublicURL, errOut.String())
	}
	if received.Resources == nil || received.Resources.DiskMB != 0 {
		t.Fatalf("resource allocation not sent: %#v", received.Resources)
	}
}

func TestSiteDeleteRequiresExplicitConfirmation(t *testing.T) {
	called := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		if r.Method != http.MethodDelete || r.URL.Path != "/v1/sites/example" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}

		_, _ = w.Write([]byte(`{"status":"deleted"}`))
	}))
	defer server.Close()
	t.Setenv("AERIS_WORKER_URL", server.URL)
	t.Setenv("AERIS_API_TOKEN", strings.Repeat("x", 32))
	var out, errOut bytes.Buffer
	if code := runSite(context.Background(), []string{"delete", "example"}, nil, &out, &errOut); code != 2 || called != 0 {
		t.Fatal("delete without confirmation was accepted")
	}
	if code := runSite(context.Background(), []string{"delete", "example", "--confirm", "other"}, nil, &out, &errOut); code != 2 || called != 0 {
		t.Fatal("delete with mismatched confirmation was accepted")
	}
	if code := runSite(context.Background(), []string{"delete", "example", "--confirm", "example"}, nil, &out, &errOut); code != 0 || called != 1 {
		t.Fatalf("confirmed delete = %d, %d calls: %s", code, called, errOut.String())
	}
}

func TestSiteInformationUpdateUsesAuthenticatedWorkerEndpoint(t *testing.T) {
	called := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		if r.Method != http.MethodPost || r.URL.Path != "/v1/sites/example/refresh-wordpress" ||
			r.Header.Get("Authorization") != "Bearer "+strings.Repeat("x", 32) {
			t.Errorf("unexpected information update request: %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"slug":"example","title":"Updated","url":"https://site.example.test"}`))
	}))
	defer server.Close()
	t.Setenv("AERIS_WORKER_URL", server.URL)
	t.Setenv("AERIS_API_TOKEN", strings.Repeat("x", 32))
	var out, errOut bytes.Buffer
	if code := runSite(context.Background(), []string{"update-information"}, nil, &out, &errOut); code != 2 || called != 0 {
		t.Fatal("information update without a slug was accepted")
	}
	if code := runSite(context.Background(), []string{"update-information", "example"}, nil, &out, &errOut); code != 0 || called != 1 || !strings.Contains(out.String(), "https://site.example.test") {
		t.Fatalf("information update = %d, %d calls: %s", code, called, errOut.String())
	}
}
