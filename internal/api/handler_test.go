package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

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
			if tc.wantStatus == http.StatusOK && response.Body.String() != "{\"api_version\":\"1\",\"service\":\"aeris-worker\"}\n" {
				t.Fatalf("unexpected worker response: %q", response.Body.String())
			}
		})
	}
}
