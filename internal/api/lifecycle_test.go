package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLifecycleRequiresAuthenticationAndPurgeConfirmation(t *testing.T) {
	handler := NewHandler("test-token", &fakeSites{})
	for _, test := range []struct {
		method, path, body, token string
		status                    int
	}{
		{http.MethodPost, "/v1/sites/example/stop", "", "", http.StatusUnauthorized},
		{http.MethodPost, "/v1/sites/example/stop", "", "test-token", http.StatusOK},
		{http.MethodDelete, "/v1/sites/example", `{"confirmation":"example"}`, "", http.StatusUnauthorized},
		{http.MethodDelete, "/v1/sites/example", `{"confirmation":"wrong"}`, "test-token", http.StatusBadRequest},
		{http.MethodDelete, "/v1/sites/example", `{"confirmation":"example","extra":true}`, "test-token", http.StatusBadRequest},
		{http.MethodDelete, "/v1/sites/example", `{"confirmation":"example"}`, "test-token", http.StatusOK},
	} {
		request := httptest.NewRequest(test.method, test.path, bytes.NewBufferString(test.body))
		if test.token != "" {
			request.Header.Set("Authorization", "Bearer "+test.token)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != test.status {
			t.Fatalf("%s %s = %d, want %d", test.method, test.path, response.Code, test.status)
		}
	}
}
