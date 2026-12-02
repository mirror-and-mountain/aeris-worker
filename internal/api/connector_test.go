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
func (s *fakeConnector) Forget(_ string) (connectors.Status, error) {
	s.calls++
	return connectors.Status{Available: true}, nil
}

type blockingConnector struct {
	fakeConnector
	entered chan struct{}
	release chan struct{}
}

func (s *blockingConnector) Configure(id, _ string) (connectors.Status, error) {
	s.calls++
	close(s.entered)
	<-s.release
	return connectors.Status{Available: true, Running: true, TunnelID: id}, nil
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
		{http.MethodPost, `{"tunnel_id":"id"}`, "", 401},
		{http.MethodPost, `{"tunnel_id":"id","token":"private-credential"}`, token, 400},
		{http.MethodPut, `{"tunnel_id":"id","token":"private-credential"}`, token, 200},
		{http.MethodPost, `{"tunnel_id":"id"}`, token, 200},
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
	if service.calls != 2 {
		t.Fatalf("invalid requests reached connector: calls=%d", service.calls)
	}
	request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNoContent {
		t.Fatal("existing API routes were not preserved")
	}
}

func TestConnectorChangesShareWorkerUpdateGateBothWays(t *testing.T) {
	token := strings.Repeat("c", 32)
	updater := &fakeWorkerUpdater{version: "v1.2.2", supported: true, status: UpdateStatus{State: "idle"}}
	connector := &blockingConnector{entered: make(chan struct{}), release: make(chan struct{})}
	handler := WithConnector(token, connector, NewHandler(token, nil, updater))

	connectorResponse := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		request := httptest.NewRequest(http.MethodPut, "/v1/cloudflare/connector", strings.NewReader(`{"tunnel_id":"id","token":"secret"}`))
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		connectorResponse <- response
	}()
	<-connector.entered
	request := httptest.NewRequest(http.MethodPost, "/v1/worker/updates", strings.NewReader(`{"version":"v1.2.3"}`))
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("update acceptance during connector change status = %d, want conflict", response.Code)
	}
	close(connector.release)
	if response := <-connectorResponse; response.Code != http.StatusOK {
		t.Fatalf("connector request status = %d", response.Code)
	}

	request = httptest.NewRequest(http.MethodPost, "/v1/worker/updates", strings.NewReader(`{"version":"v1.2.3"}`))
	request.Header.Set("Authorization", "Bearer "+token)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("update acceptance status = %d: %s", response.Code, response.Body)
	}
	for _, test := range []struct {
		method, body string
	}{
		{http.MethodPut, `{"tunnel_id":"other","token":"secret"}`},
		{http.MethodPost, `{"tunnel_id":"id"}`},
		{http.MethodDelete, `{"tunnel_id":"id"}`},
	} {
		request = httptest.NewRequest(test.method, "/v1/cloudflare/connector", strings.NewReader(test.body))
		request.Header.Set("Authorization", "Bearer "+token)
		response = httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusConflict {
			t.Errorf("%s connector mutation during update status = %d, want conflict; body=%s", test.method, response.Code, response.Body)
		}
	}
}
