package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/connectors"
)

type fakeConnector struct{ calls int }

func (s *fakeConnector) Status() connectors.Status {
	return connectors.Status{Available: true}
}
func (s *fakeConnector) Configure(id, _ string) (connectors.Status, error) {
	s.calls++
	return connectors.Status{Available: true, Running: true, TunnelID: id}, nil
}
func (s *fakeConnector) Stop(id string) (connectors.Status, error) {
	s.calls++
	return connectors.Status{Available: true, TunnelID: id}, nil
}

func TestConnectorAPIAuthenticatesRejectsExtraJSONAndDoesNotReturnCredentials(t *testing.T) {
	service := &fakeConnector{}
	token := strings.Repeat("a", 32)
	handler := WithConnector(token, service, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, test := range []struct {
		method, body, auth string
		status             int
	}{
		{http.MethodPut, `{"tunnel_id":"id","token":"private-credential"}`, "", 401},
		{http.MethodPut, `{"tunnel_id":"id","token":"private-credential","extra":true}`, token, 400},
		{http.MethodPut, `{"tunnel_id":"id","token":"private-credential"} {}`, token, 400},
		{http.MethodDelete, `{"tunnel_id":"id","token":"private-credential"}`, token, 400},
		{http.MethodPut, `{"tunnel_id":"id","token":"private-credential"}`, token, 200},
		{http.MethodGet, "", token, 200},
	} {
		request := httptest.NewRequest(test.method, "/v1/cloudflare/connector", strings.NewReader(test.body))
		request.Header.Set("Authorization", "Bearer "+test.auth)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != test.status || strings.Contains(recorder.Body.String(), "private-credential") {
			t.Fatalf("status=%d expected=%d, credential leaked=%v", recorder.Code, test.status, strings.Contains(recorder.Body.String(), "private-credential"))
		}
	}
	if service.calls != 1 {
		t.Fatalf("invalid requests reached connector: calls=%d", service.calls)
	}
	request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNoContent {
		t.Fatal("existing API routes were not preserved")
	}
}
