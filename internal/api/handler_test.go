package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

type fakeWorkerUpdater struct {
	version   string
	supported bool
	reason    string
	status    UpdateStatus
	requested string
	err       error
}

func (u *fakeWorkerUpdater) WorkerVersion() string { return u.version }
func (u *fakeWorkerUpdater) UpdateSupport() (bool, string) {
	return u.supported, u.reason
}
func (u *fakeWorkerUpdater) UpdateStatus() UpdateStatus { return u.status }
func (u *fakeWorkerUpdater) RequestUpdate(version string) error {
	u.requested = version
	if u.err == nil {
		u.status = UpdateStatus{State: "accepted", Version: &version}
	}
	return u.err
}

type busySiteService struct {
	SiteService
	busy bool
	err  error
}

type profileStatusSites struct {
	*fakeSites
	profiles sites.SizeProfiles
}

func (s *profileStatusSites) ResourceStatus() (sites.ResourceStatus, error) {
	return sites.ResourceStatus{SizeProfiles: s.profiles}, nil
}

func (s *profileStatusSites) UpdateResources(string, sites.ResourceAllocation) (sites.Site, error) {
	return sites.Site{}, nil
}

type limitSites struct {
	*fakeSites
	limit *int64
	calls int
}

func (s *limitSites) SetEnvironmentLimit(limit *int64) error {
	s.calls++
	s.limit = limit
	return nil
}

func TestEnvironmentLimitEndpointValidatesAndAuthenticates(t *testing.T) {
	service := &limitSites{fakeSites: &fakeSites{}}
	handler := NewHandler("test-token", service)
	for _, test := range []struct {
		body, token string
		status      int
	}{
		{`{"limit":3}`, "", http.StatusUnauthorized},
		{`{}`, "test-token", http.StatusBadRequest},
		{`{"limit":3,"extra":1}`, "test-token", http.StatusBadRequest},
		{`{"limit":"3"}`, "test-token", http.StatusBadRequest},
		{`{"limit":3} {}`, "test-token", http.StatusBadRequest},
		{`{"limit":3}`, "test-token", http.StatusOK},
		{`{"limit":null}`, "test-token", http.StatusOK},
	} {
		request := httptest.NewRequest(http.MethodPut, "/v1/worker/environment-limit", strings.NewReader(test.body))
		request.Header.Set("Authorization", "Bearer "+test.token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != test.status {
			t.Fatalf("body %s: got %d: %s", test.body, response.Code, response.Body)
		}
	}
	if service.calls != 2 || service.limit != nil {
		t.Fatalf("unexpected limit writes: %d %#v", service.calls, service.limit)
	}
}

func TestWorkerAdvertisesOptionalSizeProfiles(t *testing.T) {
	plan := sites.ResourcePlan{
		"development": sites.DefaultAllocation("development"),
		"staging":     sites.DefaultAllocation("staging"),
		"production":  sites.DefaultAllocation("production"),
	}
	for _, profiles := range []sites.SizeProfiles{nil, {"standard": plan}} {
		handler := NewHandler("test-token", &profileStatusSites{fakeSites: &fakeSites{}, profiles: profiles})
		for _, authenticated := range []bool{false, true} {
			request := httptest.NewRequest(http.MethodGet, "/v1/worker", nil)
			if authenticated {
				request.Header.Set("Authorization", "Bearer test-token")
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if !authenticated {
				if response.Code != http.StatusUnauthorized || strings.Contains(response.Body.String(), "size_profiles") {
					t.Fatalf("unauthenticated response: %d %s", response.Code, response.Body)
				}
				continue
			}
			var body struct {
				Resources sites.ResourceStatus `json:"resources"`
			}
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil {
				t.Fatalf("response: %d %s", response.Code, response.Body)
			}
			if (profiles == nil) != !strings.Contains(response.Body.String(), `"size_profiles"`) {
				t.Fatalf("unexpected profile presence: %s", response.Body)
			}
			if profiles != nil && body.Resources.SizeProfiles["standard"]["development"] != plan["development"] {
				t.Fatalf("unexpected profiles: %#v", body.Resources.SizeProfiles)
			}
		}
	}
}

func (s busySiteService) UpdateBusy() (bool, error) { return s.busy, s.err }

type blockingMutationSiteService struct {
	SiteService
	entered chan struct{}
	release chan struct{}
}

type emergencySiteServiceFake struct {
	SiteService
	calls    int
	released int
	tracked  int
}

func (s *emergencySiteServiceFake) EmergencyStop(_, _ string) error {
	s.calls++
	return nil
}

func (s *emergencySiteServiceFake) TrackSiteRequest(string) (func(), error) {
	s.tracked++
	return func() {}, nil
}

func (s *emergencySiteServiceFake) InspectEmergency(string) (sites.EmergencyProof, error) {
	return sites.EmergencyProof{Generation: strings.Repeat("a", 32), Metadata: strings.Repeat("b", 64), Present: true, Status: "failed"}, nil
}

func (s *emergencySiteServiceFake) ReleaseEmergency(string, sites.EmergencyProof) error {
	s.released++
	return nil
}

func TestEmergencyReleaseRequiresAuthenticationAndAcknowledgement(t *testing.T) {
	service := &emergencySiteServiceFake{}
	handler := NewHandler("test-token", service)
	for _, test := range []struct {
		token, body string
		status      int
	}{
		{"", `{"confirmation":"example","inspected":true}`, http.StatusUnauthorized},
		{"Bearer test-token", `{"confirmation":"example"}`, http.StatusBadRequest},
		{"Bearer test-token", `{"confirmation":"wrong","inspected":true}`, http.StatusBadRequest},
		{"Bearer test-token", `{"confirmation":"example","inspected":true,"proof":{}}`, http.StatusOK},
	} {
		request := httptest.NewRequest(http.MethodPost, "/v1/sites/example/abort/release", strings.NewReader(test.body))
		request.Header.Set("Authorization", test.token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != test.status {
			t.Fatalf("status = %d, want %d: %s", response.Code, test.status, response.Body)
		}
	}
	if service.released != 1 || service.tracked != 0 {
		t.Fatalf("release calls %d, tracked %d", service.released, service.tracked)
	}
}

func TestEmergencyStopRequiresAuthenticationConfirmationAndBypassesUpdateGate(t *testing.T) {
	service := &emergencySiteServiceFake{}
	gate := NewMutationGate(nil)
	if !gate.BlockForUpdate() {
		t.Fatal("could not block mutation gate")
	}
	handler := NewHandlerWithGate("test-token", service, nil, gate)
	for _, test := range []struct {
		token, body string
		status      int
	}{
		{"", `{"confirmation":"example"}`, http.StatusUnauthorized},
		{"Bearer test-token", `{"confirmation":"wrong"}`, http.StatusBadRequest},
		{"Bearer test-token", `{"confirmation":"example"}`, http.StatusOK},
	} {
		request := httptest.NewRequest(http.MethodPost, "/v1/sites/example/abort", strings.NewReader(test.body))
		request.Header.Set("Authorization", test.token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != test.status {
			t.Fatalf("status = %d, want %d: %s", response.Code, test.status, response.Body)
		}
	}
	if service.calls != 1 {
		t.Fatalf("abort calls = %d, want 1", service.calls)
	}
}

func (s blockingMutationSiteService) Create(_ sites.Request) (sites.Site, error) {
	close(s.entered)
	<-s.release
	return sites.Site{Slug: "example-site", Status: "ready"}, nil
}

func TestHealthEndpoint(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	response := httptest.NewRecorder()
	NewHandler("test-token", nil).ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("health status = %d, want %d", response.Code, http.StatusOK)
	}
	if got, want := response.Header().Get("Content-Type"), "application/json"; got != want {
		t.Fatalf("content type = %q, want %q", got, want)
	}
	if got, want := response.Body.String(), "{\"status\":\"ok\"}\n"; got != want {
		t.Fatalf("health body = %q, want %q", got, want)
	}
}

func TestHealthEndpointRejectsOtherMethods(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/healthz", nil)
	response := httptest.NewRecorder()
	NewHandler("test-token", nil).ServeHTTP(response, request)
	if response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("health POST status = %d, want %d", response.Code, http.StatusMethodNotAllowed)
	}
}

func TestWorkerAuthentication(t *testing.T) {
	for _, tc := range []struct {
		name          string
		authorization string
		wantStatus    int
	}{
		{"missing token", "", http.StatusUnauthorized},
		{"wrong token", "Bearer wrong", http.StatusUnauthorized},
		{"wrong scheme", "Basic test-token", http.StatusUnauthorized},
		{"valid token", "Bearer test-token", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/v1/worker", nil)
			request.Header.Set("Authorization", tc.authorization)
			response := httptest.NewRecorder()
			NewHandler("test-token", nil).ServeHTTP(response, request)
			if response.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", response.Code, tc.wantStatus)
			}
			if tc.wantStatus == http.StatusOK {
				var body map[string]any
				if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if body["service"] != "aeris-worker" || body["api_version"] != "1" || body["updates_supported"] != false {
					t.Fatalf("unexpected worker response: %q", response.Body.String())
				}
			}
		})
	}
}

func TestWorkerUpdateEndpointsRequireAuthentication(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		request := httptest.NewRequest(method, "/v1/worker/updates", strings.NewReader(`{"version":"v1.2.3"}`))
		response := httptest.NewRecorder()
		NewHandler("test-token", nil, &fakeWorkerUpdater{}).ServeHTTP(response, request)
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("%s status = %d, want unauthorized", method, response.Code)
		}
	}
}

func TestWorkerIdentityExposesVersionAndBooleanUpdateSupport(t *testing.T) {
	updater := &fakeWorkerUpdater{version: "v1.2.3", supported: true}
	request := httptest.NewRequest(http.MethodGet, "/v1/worker", nil)
	request.Header.Set("Authorization", "Bearer test-token")
	response := httptest.NewRecorder()
	NewHandler("test-token", nil, updater).ServeHTTP(response, request)
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["api_version"] != "1" || body["version"] != "v1.2.3" || body["updates_supported"] != true {
		t.Fatalf("worker identity = %#v", body)
	}
	if _, ok := body["updates_supported"].(bool); !ok {
		t.Fatalf("updates_supported is not a JSON boolean: %s", response.Body)
	}
}

func TestRemoteUpdateAcceptedAndPersistsStatusInHandler(t *testing.T) {
	updater := &fakeWorkerUpdater{
		version: "v1.2.2", supported: true,
		status: UpdateStatus{State: "idle"},
	}
	handler := NewHandler("test-token", nil, updater)
	request := httptest.NewRequest(http.MethodPost, "/v1/worker/updates", strings.NewReader(`{"version":"v1.2.3"}`))
	request.Header.Set("Authorization", "Bearer test-token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("POST status = %d, body %s", response.Code, response.Body)
	}
	if updater.requested != "v1.2.3" {
		t.Fatalf("requested version = %q", updater.requested)
	}

	request = httptest.NewRequest(http.MethodGet, "/v1/worker/updates", nil)
	request.Header.Set("Authorization", "Bearer test-token")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"state":"accepted"`) {
		t.Fatalf("GET status = %d, body %s", response.Code, response.Body)
	}
}

func TestRemoteUpdateUnavailableBusyAndInvalidResponses(t *testing.T) {
	for _, tc := range []struct {
		name       string
		updateErr  error
		busy       bool
		wantStatus int
	}{
		{"unavailable", ErrUpdatesUnavailable, false, http.StatusServiceUnavailable},
		{"busy", ErrUpdateBusy, false, http.StatusConflict},
		{"invalid", ErrInvalidUpdate, false, http.StatusBadRequest},
		{"site activity", nil, true, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updater := &fakeWorkerUpdater{supported: true, err: tc.updateErr, status: UpdateStatus{State: "idle"}}
			service := busySiteService{busy: tc.busy}
			request := httptest.NewRequest(http.MethodPost, "/v1/worker/updates", strings.NewReader(`{"version":"v1.2.3"}`))
			request.Header.Set("Authorization", "Bearer test-token")
			response := httptest.NewRecorder()
			NewHandler("test-token", service, updater).ServeHTTP(response, request)
			if response.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", response.Code, tc.wantStatus)
			}
		})
	}
}

func TestRemoteUpdateBlocksSiteMutationsWhileAccepted(t *testing.T) {
	updater := &fakeWorkerUpdater{supported: true, status: UpdateStatus{State: "idle"}}
	handler := NewHandler("test-token", nil, updater)
	request := httptest.NewRequest(http.MethodPost, "/v1/worker/updates", strings.NewReader(`{"version":"v1.2.3"}`))
	request.Header.Set("Authorization", "Bearer test-token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("POST status = %d", response.Code)
	}

	request = httptest.NewRequest(http.MethodPost, "/v1/sites", strings.NewReader(`{}`))
	request.Header.Set("Authorization", "Bearer test-token")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("site mutation status = %d, want conflict", response.Code)
	}
}

func TestRemoteUpdateFailureDoesNotLeaveMutationGateClosed(t *testing.T) {
	updater := &fakeWorkerUpdater{supported: true, status: UpdateStatus{State: "idle"}, err: errors.New("schedule failure")}
	handler := NewHandler("test-token", nil, updater)
	request := httptest.NewRequest(http.MethodPost, "/v1/worker/updates", strings.NewReader(`{"version":"v1.2.3"}`))
	request.Header.Set("Authorization", "Bearer test-token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST status = %d", response.Code)
	}

	request = httptest.NewRequest(http.MethodPost, "/v1/sites", strings.NewReader(`{}`))
	request.Header.Set("Authorization", "Bearer test-token")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("site service response = %d; expected gate open and nil service unavailable", response.Code)
	}
}

func TestMutationGateReopensWhenDurableUpdateFails(t *testing.T) {
	updater := &fakeWorkerUpdater{supported: true, status: UpdateStatus{State: "idle"}}
	handler := NewHandler("test-token", nil, updater)
	request := httptest.NewRequest(http.MethodPost, "/v1/worker/updates", strings.NewReader(`{"version":"v1.2.3"}`))
	request.Header.Set("Authorization", "Bearer test-token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("update POST status = %d", response.Code)
	}
	message := "build failed"
	updater.status = UpdateStatus{State: "failed", Version: strPointer("v1.2.3"), Error: &message}

	request = httptest.NewRequest(http.MethodPost, "/v1/sites", strings.NewReader(`{}`))
	request.Header.Set("Authorization", "Bearer test-token")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("site mutation status = %d; expected open gate and unavailable site service", response.Code)
	}
}

func strPointer(value string) *string { return &value }

func TestActiveSiteMutationPreventsUpdateAcceptance(t *testing.T) {
	token := "test-token"
	updater := &fakeWorkerUpdater{supported: true, status: UpdateStatus{State: "idle"}}
	service := blockingMutationSiteService{entered: make(chan struct{}), release: make(chan struct{})}
	handler := NewHandler(token, service, updater)
	siteResponse := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		request := httptest.NewRequest(http.MethodPost, "/v1/sites", strings.NewReader(`{}`))
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		siteResponse <- response
	}()
	<-service.entered

	request := httptest.NewRequest(http.MethodPost, "/v1/worker/updates", strings.NewReader(`{"version":"v1.2.3"}`))
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("update acceptance during site mutation status = %d, want conflict", response.Code)
	}
	close(service.release)
	if response := <-siteResponse; response.Code != http.StatusAccepted {
		t.Fatalf("site mutation status = %d", response.Code)
	}
}
