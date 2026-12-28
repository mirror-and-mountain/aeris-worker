package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

type fakeSites struct{ received sites.Request }

type capacityErrorSites struct {
	*fakeSites
	err error
}

type hostingSizeSites struct {
	*fakeSites
	slug, sizeID string
	allocation   sites.ResourceAllocation
}

func (s *hostingSizeSites) UpdateHostingSize(slug, sizeID string, allocation sites.ResourceAllocation) (sites.Site, error) {
	s.slug, s.sizeID, s.allocation = slug, sizeID, allocation
	return sites.Site{Application: "meros", Slug: slug, SizeID: sizeID, Resources: allocation}, nil
}

func TestHostingSizeEndpointRequiresValidRequestAndAuthorization(t *testing.T) {
	service := &hostingSizeSites{fakeSites: &fakeSites{}}
	handler := NewHandler("test-token", service)
	allocation := sites.DefaultAllocation("production")
	body, err := json.Marshal(map[string]any{"size_id": "basic", "resources": allocation})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("PUT", "/v1/sites/example/hosting-size", bytes.NewReader(body))
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized request returned %d", res.Code)
	}
	req = httptest.NewRequest("PUT", "/v1/sites/example/hosting-size", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-token")
	res = httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusOK || service.slug != "example" || service.sizeID != "basic" || service.allocation != allocation {
		t.Fatalf("size request was not forwarded: %d %#v", res.Code, service)
	}
	req = httptest.NewRequest("PUT", "/v1/sites/example/hosting-size", strings.NewReader(`{"size_id":"basic","unknown":true}`))
	req.Header.Set("Authorization", "Bearer test-token")
	res = httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusBadRequest {
		t.Fatalf("invalid request returned %d", res.Code)
	}
}

func (s *capacityErrorSites) ResourceStatus() (sites.ResourceStatus, error) {
	return sites.ResourceStatus{}, nil
}
func (s *capacityErrorSites) UpdateResources(string, sites.ResourceAllocation) (sites.Site, error) {
	return sites.Site{}, s.err
}
func (s *capacityErrorSites) Operate(string, string) (sites.Site, error) {
	return sites.Site{}, s.err
}

func TestCapacityRejectionHasStableJSONOnlyOnStartAndResize(t *testing.T) {
	service := &capacityErrorSites{fakeSites: &fakeSites{}, err: sites.ErrInsufficientResources}
	handler := NewHandler("test-token", service)
	allocation, err := json.Marshal(sites.DefaultAllocation("development"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path, body string
		stable             bool
	}{
		{"POST", "/v1/sites/example/start", "", true},
		{"PUT", "/v1/sites/example/resources", string(allocation), true},
		{"POST", "/v1/sites/example/stop", "", false},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer test-token")
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != http.StatusConflict || (strings.TrimSpace(res.Body.String()) == `{"error":"insufficient_resources"}`) != tc.stable {
			t.Fatalf("%s %s: %d %q", tc.method, tc.path, res.Code, res.Body.String())
		}
	}
	service.err = sites.ErrConflict
	req := httptest.NewRequest("POST", "/v1/sites/example/start", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusConflict || strings.Contains(res.Body.String(), "insufficient_resources") {
		t.Fatalf("ordinary conflict: %d %q", res.Code, res.Body.String())
	}
	service.err = fmt.Errorf("failure after work: %w", sites.ErrInsufficientResources)
	res = httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusConflict || strings.Contains(res.Body.String(), "insufficient_resources") {
		t.Fatalf("wrapped failure: %d %q", res.Code, res.Body.String())
	}
}

func (*fakeSites) StartEnvironmentSync(_ string, req sites.EnvironmentSyncRequest) (sites.EnvironmentSyncStatus, error) {
	if req.OperationID == "" {
		return sites.EnvironmentSyncStatus{}, sites.ErrInvalid
	}
	return sites.EnvironmentSyncStatus{OperationID: req.OperationID, State: "queued"}, nil
}
func (*fakeSites) EnvironmentSyncStatus(_ string, id string) (sites.EnvironmentSyncStatus, error) {
	return sites.EnvironmentSyncStatus{OperationID: id, State: "succeeded"}, nil
}
func (*fakeSites) RestoreEnvironmentSync(_ string, id string) (sites.EnvironmentSyncStatus, error) {
	message := "SSH restoration completed."
	return sites.EnvironmentSyncStatus{OperationID: id, State: "failed", Error: &message}, nil
}
func (*fakeSites) CancelEnvironmentSync(_ string, id string, req sites.EnvironmentSyncCancelRequest) (sites.EnvironmentSyncStatus, error) {
	if req.Source == "" || req.Destination == "" || req.Source == req.Destination {
		return sites.EnvironmentSyncStatus{}, sites.ErrInvalid
	}
	message := "Environment synchronization was canceled before it started."
	return sites.EnvironmentSyncStatus{OperationID: id, State: "failed", Error: &message}, nil
}

func (s *fakeSites) Create(request sites.Request) (sites.Site, error) {
	s.received = request
	return sites.Site{Application: "meros", Slug: request.Slug, Status: "provisioning"}, nil
}

func (*fakeSites) Get(slug string) (sites.Site, error) {
	return sites.Site{Application: "meros", Slug: slug, Status: "ready"}, nil
}

func (*fakeSites) RefreshWordPressInformation(slug string) (sites.Site, error) {
	return sites.Site{Application: "meros", Slug: slug, Title: "WordPress title", Status: "ready"}, nil
}

func (*fakeSites) CreateWordPressAdministrator(_ string, req sites.WordPressAdministratorRequest) error {
	if req.Username == "existing" {
		return sites.ErrWordPressUserExists
	}
	if req.Password == "" {
		return sites.ErrInvalid
	}
	return nil
}

func (*fakeSites) List() ([]sites.Site, error) {
	return []sites.Site{}, nil
}

func (*fakeSites) Operate(slug, action string) (sites.Site, error) {
	return sites.Site{Application: "meros", Slug: slug, Status: action}, nil
}

func (*fakeSites) Purge(slug, confirmation string) error {
	if slug != confirmation {
		return sites.ErrInvalid
	}

	return nil
}

func (*fakeSites) SSHStatus(string) (sites.SSHStatus, error) {
	return sites.SSHStatus{Fingerprints: []string{}}, nil
}
func (*fakeSites) ConfigureSSH(_ string, req sites.SSHRequest) (sites.SSHStatus, error) {
	if len(req.PublicKeys) == 0 {
		return sites.SSHStatus{}, sites.ErrInvalid
	}
	return sites.SSHStatus{Enabled: true, Port: req.Port, Fingerprints: []string{}}, nil
}
func (*fakeSites) DisableSSH(string) (sites.SSHStatus, error) {
	return sites.SSHStatus{Fingerprints: []string{}}, nil
}
func (*fakeSites) ReleaseManagedIngress(_ string, _ string, confirmed bool) error {
	if !confirmed {
		return sites.ErrInvalid
	}
	return nil
}

func (*fakeSites) UpdateAddress(slug, _, newURL string) (sites.Site, error) {
	return sites.Site{Application: "meros", Slug: slug, URL: newURL}, nil
}

func TestSiteCreationRequiresAuthenticationAndValidJSON(t *testing.T) {
	service := &fakeSites{}
	handler := NewHandler("test-token", service)
	payload := `{"slug":"example","admin_password":"temporary-secret","public_url":"https://site.example.test"}`
	request := httptest.NewRequest(http.MethodPost, "/v1/sites", bytes.NewBufferString(payload))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized || service.received.Slug != "" {
		t.Fatal("unauthenticated creation was accepted")
	}

	request = httptest.NewRequest(http.MethodPost, "/v1/sites", bytes.NewBufferString(payload))
	request.Header.Set("Authorization", "Bearer test-token")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var site sites.Site
	if response.Code != http.StatusAccepted || json.Unmarshal(response.Body.Bytes(), &site) != nil || site.Slug != "example" || service.received.AdminPassword != "temporary-secret" || service.received.PublicURL != "https://site.example.test" {
		t.Fatalf("unexpected creation response: %d %s", response.Code, response.Body.String())
	}

	request = httptest.NewRequest(http.MethodPost, "/v1/sites", bytes.NewBufferString(`{"slug":"x","unexpected":true}`))
	request.Header.Set("Authorization", "Bearer test-token")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid JSON status = %d", response.Code)
	}
}

func TestWordPressRefreshRequiresAuthentication(t *testing.T) {
	handler := NewHandler("test-token", &fakeSites{})
	for _, tc := range []struct {
		auth   string
		status int
	}{
		{"", http.StatusUnauthorized},
		{"Bearer test-token", http.StatusOK},
	} {
		request := httptest.NewRequest(http.MethodPost, "/v1/sites/example/refresh-wordpress", nil)
		request.Header.Set("Authorization", tc.auth)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != tc.status {
			t.Fatalf("status = %d, want %d", response.Code, tc.status)
		}

		if tc.status == http.StatusOK && !bytes.Contains(response.Body.Bytes(), []byte(`"title":"WordPress title"`)) {
			t.Fatalf("unexpected response %s", response.Body.String())
		}

	}
}

func TestWordPressAdministratorRequiresAuthenticationAndStrictJSON(t *testing.T) {
	handler := NewHandler("test-token", &fakeSites{})
	for _, tc := range []struct {
		auth, body string
		status     int
	}{
		{"", `{"username":"new","email":"new@example.test","password":"temporary-password"}`, http.StatusUnauthorized},
		{"Bearer test-token", `{"username":"new","email":"new@example.test","password":"temporary-password"}`, http.StatusCreated},
		{"Bearer test-token", `{"username":"existing","email":"new@example.test","password":"temporary-password"}`, http.StatusConflict},
		{"Bearer test-token", `{"username":"new","password":"temporary-password","role":"editor"}`, http.StatusBadRequest},
		{"Bearer test-token", `{"username":"new","password":"temporary-password"} {}`, http.StatusBadRequest},
	} {
		request := httptest.NewRequest(http.MethodPost, "/v1/sites/example/wordpress-administrators", bytes.NewBufferString(tc.body))
		request.Header.Set("Authorization", tc.auth)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != tc.status {
			t.Fatalf("status = %d, want %d", response.Code, tc.status)
		}
		if strings.Contains(response.Body.String(), "temporary-password") {
			t.Fatal("API response exposed administrator password")
		}
		if tc.status == http.StatusConflict && !bytes.Contains(response.Body.Bytes(), []byte(`"error":"wordpress_user_exists"`)) {
			t.Fatal("duplicate account error was not distinguished")
		}
	}
}

type analyticsSites struct {
	*fakeSites
	slug      string
	analytics sites.Analytics
}

func (s *analyticsSites) UpdateAnalytics(slug string, analytics sites.Analytics) (sites.Site, error) {
	if err := analytics.Validate(); err != nil {
		return sites.Site{}, err
	}
	s.slug, s.analytics = slug, analytics
	return sites.Site{Application: "meros", Slug: slug, Analytics: &analytics}, nil
}

func TestAnalyticsEndpointForwardsValidRequests(t *testing.T) {
	service := &analyticsSites{fakeSites: &fakeSites{}}
	handler := NewHandler("test-token", service)
	body := `{"script_url":"https://analytics.example.com/script.js","website_id":"0b0f6c6e-5d5c-4c58-9a83-2f0d8b7f7e11"}`
	for _, test := range []struct {
		token, body string
		want        int
	}{
		{"", body, http.StatusUnauthorized},
		{"test-token", body, http.StatusOK},
		{"test-token", `{"script_url":"","website_id":"","extra":1}`, http.StatusBadRequest},
		{"test-token", `{"script_url":"http://analytics.example.com/script.js","website_id":"0b0f6c6e-5d5c-4c58-9a83-2f0d8b7f7e11"}`, http.StatusBadRequest},
	} {
		req := httptest.NewRequest("PUT", "/v1/sites/example/analytics", strings.NewReader(test.body))
		if test.token != "" {
			req.Header.Set("Authorization", "Bearer "+test.token)
		}
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != test.want {
			t.Errorf("%s returned %d, want %d", test.body, res.Code, test.want)
		}
	}
	if service.slug != "example" || service.analytics.WebsiteID != "0b0f6c6e-5d5c-4c58-9a83-2f0d8b7f7e11" {
		t.Fatalf("analytics request was not forwarded: %#v", service)
	}
}
