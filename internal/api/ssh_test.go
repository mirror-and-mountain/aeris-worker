package api

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

func TestSSHAPIAuthenticationAndJSON(t *testing.T) {
	handler := NewHandler("test-token", &fakeSites{})
	for _, tc := range []struct {
		method, body, auth string
		want               int
	}{
		{"GET", "", "", 401}, {"PUT", `{"public_keys":["key"]}`, "", 401},
		{"DELETE", "", "", 401}, {"GET", "", "Bearer test-token", 200},
		{"PUT", `{"public_keys":["key"],"port":1234}`, "Bearer test-token", 200},
		{"PUT", `{"public_keys":["key"],"unknown":true}`, "Bearer test-token", 400},
		{"PUT", `{"public_keys":["key"]} {}`, "Bearer test-token", 400},
		{"PUT", `{"public_keys":[]}`, "Bearer test-token", 400},
		{"DELETE", "", "Bearer test-token", 200},
	} {
		req := httptest.NewRequest(tc.method, "/v1/sites/example/ssh", strings.NewReader(tc.body))
		req.Header.Set("Authorization", tc.auth)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != tc.want {
			t.Errorf("%s %q = %d, want %d", tc.method, tc.body, response.Code, tc.want)
		}
	}
}

func TestEnvironmentAddressAndIngressAPIValidation(t *testing.T) {
	handler := NewHandler("test-token", &fakeSites{})
	for _, tc := range []struct {
		method, path, body, auth string
		want                     int
	}{
		{"PUT", "/v1/sites/example/environment-config", `{"sync_templates":{}}`, "", 401},
		{"PUT", "/v1/sites/example/environment-config", `{"sync_templates":{}}`, "Bearer test-token", 200},
		{"PUT", "/v1/sites/example/environment-config", `{"sync_templates":{},"unknown":true}`, "Bearer test-token", 400},
		{"POST", "/v1/sites/example/address", `{"expected_url":"https://old.example.test","public_url":"https://new.example.test"}`, "", 401},
		{"POST", "/v1/sites/example/address", `{"expected_url":"https://old.example.test","public_url":"https://new.example.test"}`, "Bearer test-token", 200},
		{"POST", "/v1/sites/example/address", `{"public_url":"x","extra":true}`, "Bearer test-token", 400},
		{"DELETE", "/v1/sites/example/ingress", `{"hostname":"example.test","confirmed_removed":false}`, "Bearer test-token", 400},
		{"DELETE", "/v1/sites/example/ingress", `{"hostname":"example.test","confirmed_removed":true}`, "Bearer test-token", 200},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", tc.auth)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != tc.want {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, response.Code, tc.want)
		}
	}
}

func TestPortalAutomationAndSyncAPI(t *testing.T) {
	handler := NewHandler("test-token", &fakeSites{})
	selectionRequest := `{"operation_id":"12345678-1234-4234-8234-123456789abc","source":"development","destination":"staging","selection":{"theme":true,"plugins":false,"uploads":false,"database":false,"tables":[]}}`
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"GET", "/v1/sites/example/ssh/automation", "", 200},
		{"PUT", "/v1/sites/example/ssh/automation", `{"public_key":"ssh-ed25519 key","enable":false}`, 200},
		{"PUT", "/v1/sites/example/ssh/automation", `{"public_key":"key","private_key":"secret"}`, 400},
		{"PUT", "/v1/sites/example/ssh/automation", `{"public_key":"key"} {}`, 400},
		{"PUT", "/v1/sites/example/ssh/automation", `{}`, 400},
		{"POST", "/v1/sites/example/environment-sync", selectionRequest, 202},
		{"POST", "/v1/sites/example/environment-sync", `{"operation_id":"12345678-1234-4234-8234-123456789abc","source":"development","destination":"staging","private_key":"secret","temporary_ssh":true}`, 400},
		{"POST", "/v1/sites/example/environment-sync", `{"operation_id":"uuid","command":"whoami"}`, 400},
		{"POST", "/v1/sites/example/environment-sync", `{"operation_id":"uuid"} {}`, 400},
		{"POST", "/v1/sites/example/environment-sync", `{}`, 400},
		{"GET", "/v1/sites/example/environment-sync/12345678-1234-4234-8234-123456789abc", "", 200},
		{"POST", "/v1/sites/example/environment-sync/12345678-1234-4234-8234-123456789abc/restore", "", 200},
		{"POST", "/v1/sites/example/environment-sync/12345678-1234-4234-8234-123456789abc/restore", `{}`, 200},
		{"POST", "/v1/sites/example/environment-sync/12345678-1234-4234-8234-123456789abc/restore", `{"private_key":"secret"}`, 400},
		{"POST", "/v1/sites/example/environment-sync/12345678-1234-4234-8234-123456789abc/cancel", `{"source":"development","destination":"staging"}`, 200},
		{"POST", "/v1/sites/example/environment-sync/12345678-1234-4234-8234-123456789abc/cancel", `{"source":"development","destination":"staging","private_key":"secret"}`, 400},
		{"POST", "/v1/sites/example/environment-sync/12345678-1234-4234-8234-123456789abc/cancel", `{"source":"development","destination":"staging"} {}`, 400},
		{"POST", "/v1/sites/example/environment-sync/12345678-1234-4234-8234-123456789abc/cancel", `{}`, 400},
	} {
		for _, authorized := range []bool{false, true} {
			request := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			if authorized {
				request.Header.Set("Authorization", "Bearer test-token")
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			want := tc.want
			if !authorized {
				want = 401
			}
			if response.Code != want {
				t.Errorf("%s %s authenticated=%v: %d %s", tc.method, tc.path, authorized, response.Code, response.Body.String())
			}
			if strings.Contains(response.Body.String(), "secret") {
				t.Fatal("private key reflected in response")
			}
			if authorized && want == 200 && strings.HasSuffix(tc.path, "/ssh/automation") && !strings.Contains(response.Body.String(), `"automation_fingerprint":`) {
				t.Fatal("automation response missing fingerprint")
			}
			if authorized && want == 202 && (!strings.Contains(response.Body.String(), `"error":null`) || !strings.Contains(response.Body.String(), `"ssh_restored":true`)) {
				t.Fatal("sync response does not match contract")
			}
		}
	}
}

type tableFakeSites struct{ fakeSites }

func (tableFakeSites) EnvironmentTables(_, _ string) ([]string, error) {
	return []string{"wp_options", "wp_posts"}, nil
}
func (tableFakeSites) SiteTables(string) ([]string, error) {
	return []string{"wp_options", "wp_posts"}, nil
}
func (tableFakeSites) SelectiveSyncSupported() bool { return true }

type retainedCancelFakeSites struct {
	tableFakeSites
	request sites.EnvironmentSyncCancelRequest
}

func (*retainedCancelFakeSites) RetainedSyncCancellationSupported() bool { return true }
func (s *retainedCancelFakeSites) CancelEnvironmentSync(_ string, id string, req sites.EnvironmentSyncCancelRequest) (sites.EnvironmentSyncStatus, error) {
	s.request = req
	return sites.EnvironmentSyncStatus{OperationID: id, State: "running", SSHRestored: true}, nil
}

func TestNativeSyncCapabilitiesAndTableListAPI(t *testing.T) {
	handler := NewHandler("test-token", &tableFakeSites{})
	workerRequest := httptest.NewRequest("GET", "/v1/worker", nil)
	workerRequest.Header.Set("Authorization", "Bearer test-token")
	workerResponse := httptest.NewRecorder()
	handler.ServeHTTP(workerResponse, workerRequest)
	if workerResponse.Code != 200 || !strings.Contains(workerResponse.Body.String(), `"selective_sync_supported":true`) ||
		!strings.Contains(workerResponse.Body.String(), `"retained_sync_cancellation_supported":false`) ||
		!strings.Contains(workerResponse.Body.String(), `/v1/sites/{slug}/tables`) {
		t.Fatalf("native sync capabilities = %d %s", workerResponse.Code, workerResponse.Body.String())
	}

	tablesRequest := httptest.NewRequest("GET", "/v1/sites/stage/tables", nil)
	tablesRequest.Header.Set("Authorization", "Bearer test-token")
	tablesResponse := httptest.NewRecorder()
	handler.ServeHTTP(tablesResponse, tablesRequest)
	if tablesResponse.Code != 200 || tablesResponse.Body.String() != "{\"tables\":[\"wp_options\",\"wp_posts\"]}\n" {
		t.Fatalf("table list = %d %s", tablesResponse.Code, tablesResponse.Body.String())
	}
}

func TestRetainedSyncCancellationCapabilityAndRequest(t *testing.T) {
	service := &retainedCancelFakeSites{}
	handler := NewHandler("test-token", service)
	workerRequest := httptest.NewRequest("GET", "/v1/worker", nil)
	workerRequest.Header.Set("Authorization", "Bearer test-token")
	workerResponse := httptest.NewRecorder()
	handler.ServeHTTP(workerResponse, workerRequest)
	if workerResponse.Code != 200 || !strings.Contains(workerResponse.Body.String(), `"retained_sync_cancellation_supported":true`) {
		t.Fatalf("retained cancellation capability = %d %s", workerResponse.Code, workerResponse.Body.String())
	}
	request := httptest.NewRequest("POST", "/v1/sites/root/environment-sync/12345678-1234-4234-8234-123456789abc/cancel",
		strings.NewReader(`{"source":"development","destination":"staging","retain_fence":true}`))
	request.Header.Set("Authorization", "Bearer test-token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != 200 || !service.request.RetainFence || service.request.Source != "development" || service.request.Destination != "staging" {
		t.Fatalf("retained cancellation = %d %s %#v", response.Code, response.Body.String(), service.request)
	}
}
