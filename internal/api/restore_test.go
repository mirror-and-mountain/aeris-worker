package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

type restoreSites struct {
	fakeSites
	body []byte
	req  sites.RestoreRequest
	keep bool
}

func (*restoreSites) RestoreSupported() bool              { return true }
func (*restoreSites) ExternalRestoreSupported() bool      { return true }
func (*restoreSites) BackupKeepStoppedSupported() bool    { return true }
func (*restoreSites) RestoreResourceHoldsSupported() bool { return true }
func (*restoreSites) CreateResourceHold(sites.ResourceHoldRequest) (sites.ResourceHold, error) {
	return sites.ResourceHold{}, nil
}
func (*restoreSites) ResourceHold(string) (sites.ResourceHold, error) {
	return sites.ResourceHold{}, nil
}
func (*restoreSites) ReleaseResourceHold(string) error { return nil }
func (s *restoreSites) StartBackupWithOptions(slug, id string, keep bool) (sites.BackupStatus, error) {
	s.keep = keep
	return sites.BackupStatus{OperationID: id, SiteSlug: slug, KeepStopped: keep}, nil
}
func (s *restoreSites) StartBackup(slug, id string) (sites.BackupStatus, error) {
	return s.StartBackupWithOptions(slug, id, false)
}
func (*restoreSites) BackupStatus(string, string) (sites.BackupStatus, error) {
	return sites.BackupStatus{}, nil
}
func (*restoreSites) OpenBackup(string, string) (*os.File, sites.BackupStatus, error) {
	return nil, sites.BackupStatus{}, nil
}
func (*restoreSites) DeleteBackup(string, string) error { return nil }

func (s *restoreSites) UploadRestore(id string, size int64, digest string, body io.Reader) (sites.RestoreReceipt, error) {
	s.body, _ = io.ReadAll(body)
	return sites.RestoreReceipt{OperationID: id, Size: size, SHA256: digest}, nil
}

func TestWorkerAdvertisesAvailableRestoreCapabilities(t *testing.T) {
	token := strings.Repeat("x", 32)
	service := &restoreSites{}
	for _, test := range []struct {
		service SiteService
		want    bool
	}{{service, true}, {nil, false}} {
		handler := NewHandler(token, test.service)
		request := httptest.NewRequest(http.MethodGet, "/v1/worker", nil)
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		var data map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &data); err != nil || data["restores_supported"] != test.want ||
			data["external_restore_supported"] != test.want || data["backup_keep_stopped_supported"] != test.want ||
			data["restore_resource_holds_supported"] != test.want {
			t.Fatalf("capabilities = %s (%v)", response.Body.String(), err)
		}
	}
	handler := NewHandler(token, service)
	request := httptest.NewRequest(http.MethodPost, "/v1/sites/example/backups", strings.NewReader(`{"operation_id":"11111111-2222-4333-8444-555555555555","keep_stopped":true}`))
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted || !service.keep || !strings.Contains(response.Body.String(), `"keep_stopped":true`) {
		t.Fatalf("migration backup options not honored: %d %s", response.Code, response.Body.String())
	}
}
func (*restoreSites) DeleteRestoreBundle(string) error { return nil }
func (s *restoreSites) StartRestore(slug string, req sites.RestoreRequest) (sites.RestoreStatus, error) {
	s.req = req
	return sites.RestoreStatus{OperationID: req.OperationID, SiteSlug: slug, State: "queued", Phase: "queued"}, nil
}
func (*restoreSites) RestoreStatus(slug, id string) (sites.RestoreStatus, error) {
	return sites.RestoreStatus{OperationID: id, SiteSlug: slug, State: "running", Phase: "importing database"}, nil
}

type demoRestoreSites struct {
	restoreSites
	supported bool
	request   sites.DemoRestoreRequest
}

func (s *demoRestoreSites) DemoRestoreSupported() bool { return s.supported }
func (s *demoRestoreSites) StartDemoRestore(slug string, req sites.DemoRestoreRequest) (sites.RestoreStatus, error) {
	s.request = req
	return sites.RestoreStatus{OperationID: req.Restore.OperationID, SiteSlug: slug, State: "queued", Phase: "queued"}, nil
}

func TestDemoRestoreEndpointAndCapability(t *testing.T) {
	token := strings.Repeat("x", 32)
	service := &demoRestoreSites{supported: true}
	handler := NewHandler(token, service)
	id := "11111111-2222-4333-8444-555555555555"
	password := "demo-secret-password-123"
	body := `{"restore":{"operation_id":"` + id + `"},"options":{"lifetime_seconds":3600,"reset_tables":[]},"administrator":{"username":"demo","email":"demo@example.test","password":"` + password + `"}}`
	for _, tc := range []struct {
		method, path, body string
		auth               bool
		status             int
	}{
		{http.MethodGet, "/v1/worker", "", true, http.StatusOK},
		{http.MethodPost, "/v1/sites/demo/demo-restores", body, false, http.StatusUnauthorized},
		{http.MethodPost, "/v1/sites/demo/demo-restores", body, true, http.StatusAccepted},
		{http.MethodPost, "/v1/sites/demo/demo-restores", `{"options":{"extra":true}}`, true, http.StatusBadRequest},
		{http.MethodPost, "/v1/sites/demo/demo-restores", body + `{}`, true, http.StatusBadRequest},
		{http.MethodPost, "/v1/sites/demo/demo-restores", `{"extra":"` + strings.Repeat("a", 50<<10) + `"}`, true, http.StatusBadRequest},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		if tc.auth {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != tc.status || strings.Contains(response.Body.String(), password) {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, response.Code, response.Body.String())
		}
		if tc.method == http.MethodGet && !strings.Contains(response.Body.String(), `"demo_restore_supported":true`) {
			t.Fatalf("missing demo capability: %s", response.Body.String())
		}
	}
	if service.request.Administrator.Password != password || service.request.Restore.OperationID != id {
		t.Fatal("demo request was not passed to the service")
	}
	service.supported = false
	req := httptest.NewRequest(http.MethodPost, "/v1/sites/demo/demo-restores", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("unsupported demo restore: %d", response.Code)
	}
}

func TestRestoreEndpointsAuthenticateAndBoundJSON(t *testing.T) {
	token := strings.Repeat("x", 32)
	service := &restoreSites{}
	handler := NewHandler(token, service)
	id := "11111111-2222-4333-8444-555555555555"
	digest := strings.Repeat("a", 64)
	for _, test := range []struct {
		method, path, body string
		status             int
	}{
		{http.MethodPut, "/v1/restores/" + id + "/bundle", "bundle", http.StatusOK},
		{http.MethodPost, "/v1/sites/example/restores", `{"operation_id":"` + id + `","size":6,"sha256":"` + digest + `","create":{"theme_slug":"theme","environment":"development","title":"Test","resource_hold_id":"0123456789abcdef0123456789abcdef","managed_ingress":true,"managed_ingress_hostname":"vanity.example.test","public_url":"https://custom.example.test"},"external_source":{"site_slug":"remote","environment":"staging"}}`, http.StatusAccepted},
		{http.MethodGet, "/v1/sites/example/restores/" + id, "", http.StatusOK},
		{http.MethodDelete, "/v1/restores/" + id + "/bundle", "", http.StatusNoContent},
		{http.MethodPost, "/v1/sites/example/restores", `{"extra":true}`, http.StatusBadRequest},
		{http.MethodPost, "/v1/sites/example/restores", `{"external_source":{"site_slug":"remote","environment":"staging","extra":true}}`, http.StatusBadRequest},
		{http.MethodPost, "/v1/sites/example/restores", `{"create":{"reserve_all_environments":true}}`, http.StatusBadRequest},
		{http.MethodPost, "/v1/sites/example/restores", `{"create":{"resource_plan":{}}}`, http.StatusBadRequest},
		{http.MethodPost, "/v1/sites/example/restores", `{"operation_id":"` + strings.Repeat("a", 5000) + `"}`, http.StatusBadRequest},
	} {
		request := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
		request.Header.Set("X-Backup-Size", "6")
		request.Header.Set("X-Backup-SHA256", digest)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("unauthorized %s: %d", test.path, response.Code)
		}
		request = httptest.NewRequest(test.method, test.path, bytes.NewBufferString(test.body))
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("X-Backup-Size", "6")
		request.Header.Set("X-Backup-SHA256", digest)
		response = httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != test.status {
			t.Fatalf("%s %s: %d %s", test.method, test.path, response.Code, response.Body.String())
		}
	}
	if string(service.body) != "bundle" || service.req.OperationID != id || service.req.Create == nil || service.req.Create.ManagedIngressHostname != "vanity.example.test" ||
		service.req.Create.ResourceHoldID != "0123456789abcdef0123456789abcdef" ||
		service.req.ExternalSource == nil || service.req.ExternalSource.SiteSlug != "remote" || service.req.ExternalSource.Environment != "staging" {
		t.Fatal("bundle or request not passed through")
	}
}
