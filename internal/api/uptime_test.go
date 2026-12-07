package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

type uptimeSites struct {
	*fakeSites
	calls int
}

func (s *uptimeSites) ConfigureUptime(slug string, req sites.UptimeRequest) (sites.UptimeStatus, error) {
	if slug != "example" || req.Enabled == nil || req.ExpectedURL == "" || req.Token == "" {
		return sites.UptimeStatus{}, sites.ErrInvalid
	}
	s.calls++
	return sites.UptimeStatus{Enabled: *req.Enabled, Token: req.Token, State: "waiting", Transitions: []sites.UptimeTransition{}}, nil
}

func TestUptimeEndpointRequiresAuthenticationAndStrictBoundedJSON(t *testing.T) {
	service := &uptimeSites{fakeSites: &fakeSites{}}
	handler := NewHandler("test-token", service)
	body := `{"enabled":true,"token":"10000000-0000-4000-8000-000000000001","expected_url":"http://localhost:18082"}`
	for _, tc := range []struct {
		name, body, token string
		code              int
	}{
		{"unauthenticated", body, "", http.StatusUnauthorized},
		{"valid", body, "test-token", http.StatusOK},
		{"missing enable", `{"token":"x","expected_url":"http://localhost:18082"}`, "test-token", http.StatusBadRequest},
		{"unknown target", `{"enabled":true,"token":"x","expected_url":"x","url":"http://169.254.169.254"}`, "test-token", http.StatusBadRequest},
		{"trailing data", body + `{}`, "test-token", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, "/v1/sites/example/uptime", strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+tc.token)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			if response.Code != tc.code {
				t.Fatalf("status %d, want %d: %s", response.Code, tc.code, response.Body.String())
			}
		})
	}
	if service.calls != 1 {
		t.Fatalf("invalid requests reached the service: %d", service.calls)
	}
	request := httptest.NewRequest(http.MethodGet, "/v1/worker", nil)
	request.Header.Set("Authorization", "Bearer test-token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if !strings.Contains(response.Body.String(), `"uptime_supported":true`) {
		t.Fatalf("capability missing: %s", response.Body.String())
	}
}
