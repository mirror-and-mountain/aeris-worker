package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

type fakeDistributedSync struct {
	*fakeSites
	action string
	body   string
}

type capableDistributedSync struct{ *fakeDistributedSync }

func (*capableDistributedSync) EnvironmentTables(_, _ string) ([]string, error) { return nil, nil }
func (*capableDistributedSync) SiteTables(string) ([]string, error)             { return nil, nil }
func (*capableDistributedSync) SelectiveSyncSupported() bool                    { return true }

func (s *fakeDistributedSync) AcquireDistributedSyncFence(_ string, req sites.DistributedSyncFenceRequest) (sites.DistributedSyncFenceStatus, error) {
	s.action = "fence"
	return sites.DistributedSyncFenceStatus{OperationID: req.OperationID, State: "held"}, nil
}
func (s *fakeDistributedSync) CancelDistributedSync(_ string, req sites.DistributedSyncFenceRequest) (sites.DistributedSyncFenceStatus, error) {
	s.action = "cancel"
	return sites.DistributedSyncFenceStatus{OperationID: req.OperationID, State: "held"}, nil
}
func (s *fakeDistributedSync) ReleaseDistributedSyncFence(_ string, req sites.DistributedSyncFenceRequest, inspected bool) (sites.DistributedSyncFenceStatus, error) {
	if !inspected {
		return sites.DistributedSyncFenceStatus{}, sites.ErrConflict
	}
	s.action = "release"
	return sites.DistributedSyncFenceStatus{OperationID: req.OperationID, State: "released"}, nil
}
func (s *fakeDistributedSync) DistributedSyncStatus(_ string, req sites.DistributedSyncFenceRequest) (sites.DistributedSyncExportStatus, error) {
	s.action = "status"
	return sites.DistributedSyncExportStatus{OperationID: req.OperationID, State: "running"}, nil
}
func (s *fakeDistributedSync) StartDistributedSyncSafetyBackup(_ string, id string, _ sites.DistributedSyncFenceRequest) (sites.BackupStatus, error) {
	s.action = "safety-backup"
	return sites.BackupStatus{OperationID: id, State: "queued"}, nil
}
func (s *fakeDistributedSync) ExportDistributedSync(_ string, req sites.DistributedSyncFenceRequest) (sites.DistributedSyncExportStatus, error) {
	s.action = "export"
	return sites.DistributedSyncExportStatus{OperationID: req.OperationID, State: "running"}, nil
}
func (s *fakeDistributedSync) ExportThemeSeed(_ string, req sites.DistributedSyncFenceRequest) (sites.DistributedSyncExportStatus, error) {
	s.action = "seed-export"
	return sites.DistributedSyncExportStatus{OperationID: req.OperationID, State: "running"}, nil
}
func (s *fakeDistributedSync) CancelThemeSeedUpload(receipt sites.RestoreReceipt) (bool, error) {
	s.action = "seed-cancel"
	return false, nil
}
func (s *fakeDistributedSync) StartDistributedSyncImport(_ string, req sites.DistributedSyncFenceRequest) (sites.DistributedSyncExportStatus, error) {
	s.action = "import"
	return sites.DistributedSyncExportStatus{OperationID: req.OperationID, State: "running"}, nil
}
func (s *fakeDistributedSync) OpenDistributedSyncBundleByID(_, id string) (io.ReadCloser, sites.DistributedSyncExportStatus, error) {
	s.action = "download"
	return io.NopCloser(strings.NewReader("bundle")), sites.DistributedSyncExportStatus{OperationID: id, Size: 6}, nil
}
func (s *fakeDistributedSync) UploadDistributedSyncBundleByID(_, id string, size int64, digest string, body io.Reader) (sites.DistributedSyncExportStatus, error) {
	data, err := io.ReadAll(body)
	s.action, s.body = "upload", string(data)
	return sites.DistributedSyncExportStatus{OperationID: id, Size: size, SHA256: digest}, err
}

func TestDistributedSyncTransport(t *testing.T) {
	service := &fakeDistributedSync{fakeSites: &fakeSites{}}
	mux := http.NewServeMux()
	registerDistributedSyncRoutes(mux, func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer test-token" {
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}

			next(w, r)
		}
	}, service)
	const base = "/v1/sites/example/distributed-sync/"
	const fence = `{"operation_id":"12345678-1234-4234-8234-123456789abc"}`
	for _, action := range []string{"fence", "cancel", "status", "export", "seed-export", "import"} {
		request := httptest.NewRequest("POST", base+action, strings.NewReader(fence))
		request.Header.Set("Authorization", "Bearer test-token")
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != http.StatusOK || service.action != action {
			t.Fatalf("%s: %d %q, action %q", action, response.Code, response.Body.String(), service.action)
		}
	}
	request := httptest.NewRequest("POST", base+"fence", strings.NewReader(fence+` {}`))
	request.Header.Set("Authorization", "Bearer test-token")
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("multiple JSON values accepted: %d", response.Code)
	}
	request = httptest.NewRequest("POST", base+"fence", strings.NewReader(fence))
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized request accepted: %d", response.Code)
	}
	request = httptest.NewRequest("POST", base+"release", strings.NewReader(`{"fence":`+fence+`,"inspected":true}`))
	request.Header.Set("Authorization", "Bearer test-token")
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK || service.action != "release" {
		t.Fatalf("release: %d %q", response.Code, response.Body.String())
	}
	request = httptest.NewRequest("POST", base+"safety-backup", strings.NewReader(`{"fence":`+fence+`,"backup_id":"backup-id"}`))
	request.Header.Set("Authorization", "Bearer test-token")
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted || service.action != "safety-backup" {
		t.Fatalf("safety backup: %d %q", response.Code, response.Body.String())
	}
	request = httptest.NewRequest("POST", "/v1/restores/12345678-1234-4234-8234-123456789abc/seed-cancel", strings.NewReader(fence))
	request.Header.Set("Authorization", "Bearer test-token")
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK || service.action != "seed-cancel" || !strings.Contains(response.Body.String(), `"active":false`) {
		t.Fatalf("seed cancellation: %d %q", response.Code, response.Body.String())
	}
	request = httptest.NewRequest("POST", "/v1/restores/other/seed-cancel", strings.NewReader(fence))
	request.Header.Set("Authorization", "Bearer test-token")
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("mismatched seed cancellation accepted: %d", response.Code)
	}
	request = httptest.NewRequest("POST", "/v1/restores/12345678-1234-4234-8234-123456789abc/seed-cancel", strings.NewReader(fence))
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized seed cancellation accepted: %d", response.Code)
	}
	request = httptest.NewRequest("PUT", base+"test-operation/bundle", strings.NewReader("bundle"))
	request.Header.Set("Authorization", "Bearer test-token")
	request.Header.Set("X-Backup-Size", "6")
	request.Header.Set("X-Backup-SHA256", "digest")
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK || service.action != "upload" || service.body != "bundle" {
		t.Fatalf("upload: %d %q", response.Code, response.Body.String())
	}
	request = httptest.NewRequest("PUT", base+"test-operation/bundle", strings.NewReader("bundle"))
	request.Header.Set("Authorization", "Bearer test-token")
	request.Header.Set("X-Backup-Size", "0")
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid upload size accepted: %d", response.Code)
	}
	request = httptest.NewRequest("GET", base+"test-operation/bundle", nil)
	request.Header.Set("Authorization", "Bearer test-token")
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK || service.action != "download" || response.Body.String() != "bundle" ||
		response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("download: %d %q", response.Code, response.Body.String())
	}
}

func TestDistributedSyncRegisteredAndCapabilityGated(t *testing.T) {
	service := &capableDistributedSync{&fakeDistributedSync{fakeSites: &fakeSites{}}}
	handler := NewHandler("test-token", service)
	request := httptest.NewRequest("GET", "/v1/worker", nil)
	request.Header.Set("Authorization", "Bearer test-token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"distributed_sync_supported":true`) {
		t.Fatalf("distributed capability: %d %s", response.Code, response.Body.String())
	}
	request = httptest.NewRequest("POST", "/v1/sites/example/distributed-sync/fence",
		strings.NewReader(`{"operation_id":"12345678-1234-4234-8234-123456789abc"}`))
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized || service.action != "" {
		t.Fatalf("unauthorized fence: %d %s", response.Code, response.Body.String())
	}
	request = httptest.NewRequest("POST", "/v1/sites/example/distributed-sync/fence",
		strings.NewReader(`{"operation_id":"12345678-1234-4234-8234-123456789abc"}`))
	request.Header.Set("Authorization", "Bearer test-token")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || service.action != "fence" {
		t.Fatalf("authenticated fence: %d %s", response.Code, response.Body.String())
	}

	handler = NewHandler("test-token", &tableFakeSites{})
	request = httptest.NewRequest("GET", "/v1/worker", nil)
	request.Header.Set("Authorization", "Bearer test-token")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"distributed_sync_supported":false`) {
		t.Fatalf("unsupported capability: %d %s", response.Code, response.Body.String())
	}
}
