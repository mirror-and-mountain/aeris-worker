package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

type backupSites struct {
	fakeSites
	file string
}

func (*backupSites) StartBackup(slug, id string) (sites.BackupStatus, error) {
	return sites.BackupStatus{OperationID: id, SiteSlug: slug, State: "queued", Phase: "queued"}, nil
}
func (*backupSites) BackupStatus(slug, id string) (sites.BackupStatus, error) {
	return sites.BackupStatus{OperationID: id, SiteSlug: slug, State: "succeeded", Size: 6}, nil
}
func (s *backupSites) OpenBackup(slug, id string) (*os.File, sites.BackupStatus, error) {
	file, err := os.Open(s.file)
	return file, sites.BackupStatus{OperationID: id, SiteSlug: slug, Size: 6}, err
}
func (*backupSites) DeleteBackup(string, string) error { return nil }

func TestBackupEndpointsRequireAuthenticationAndStreamBundle(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "bundle-")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("bundle"); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	token := strings.Repeat("x", 32)
	handler := NewHandler(token, &backupSites{file: file.Name()})
	path := "/v1/sites/example/backups/aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	for _, test := range []struct {
		method, path, body string
		status             int
	}{
		{http.MethodPost, "/v1/sites/example/backups", `{"operation_id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"}`, http.StatusAccepted},
		{http.MethodGet, path, "", http.StatusOK},
		{http.MethodGet, path + "/bundle", "", http.StatusOK},
		{http.MethodDelete, path, "", http.StatusNoContent},
	} {
		request := httptest.NewRequest(test.method, test.path, bytes.NewBufferString(test.body))
		unauthorized := httptest.NewRecorder()
		handler.ServeHTTP(unauthorized, request)
		if unauthorized.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without token: %d", test.method, test.path, unauthorized.Code)
		}
		request = httptest.NewRequest(test.method, test.path, bytes.NewBufferString(test.body))
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != test.status {
			t.Fatalf("%s %s: %d %s", test.method, test.path, response.Code, response.Body.String())
		}
		if strings.HasSuffix(test.path, "/bundle") && (response.Body.String() != "bundle" || response.Header().Get("Cache-Control") != "no-store") {
			t.Fatalf("unexpected bundle response: %#v %q", response.Header(), response.Body.String())
		}
	}
}
