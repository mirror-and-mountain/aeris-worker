package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

type usageSites struct {
	*fakeSites
	supported bool
	inspect   func(context.Context) ([]sites.EnvironmentUsage, error)
}

func (s *usageSites) UsageSupported() bool { return s.supported }
func (s *usageSites) InspectUsage(ctx context.Context) ([]sites.EnvironmentUsage, error) {
	return s.inspect(ctx)
}

func usageRequest(handler http.Handler, token string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, "/v1/worker/usage", nil)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestWorkerUsageAuthenticationSupportAndErrors(t *testing.T) {
	service := &usageSites{fakeSites: &fakeSites{}, supported: true}
	calls := 0
	service.inspect = func(context.Context) ([]sites.EnvironmentUsage, error) {
		calls++
		return nil, errors.New("private credentials: secret")
	}
	handler := NewHandler("test-token", service)
	for _, token := range []string{"", "wrong-token"} {
		if response := usageRequest(handler, token); response.Code != http.StatusUnauthorized || calls != 0 {
			t.Fatalf("unauthenticated request: %d calls %d", response.Code, calls)
		}
	}
	response := usageRequest(handler, "test-token")
	if response.Code != http.StatusServiceUnavailable || strings.Contains(response.Body.String(), "secret") || !strings.Contains(response.Body.String(), `"usage_unavailable"`) {
		t.Fatalf("unsafe error response: %d %s", response.Code, response.Body)
	}
	service.supported = false
	response = usageRequest(handler, "test-token")
	if response.Code != http.StatusNotImplemented || !strings.Contains(response.Body.String(), `"usage_unsupported"`) || calls != 1 {
		t.Fatalf("unsupported request: %d %s calls %d", response.Code, response.Body, calls)
	}
	request := httptest.NewRequest(http.MethodGet, "/v1/worker", nil)
	request.Header.Set("Authorization", "Bearer test-token")
	status := httptest.NewRecorder()
	handler.ServeHTTP(status, request)
	var body map[string]any
	if err := json.Unmarshal(status.Body.Bytes(), &body); err != nil || body["usage_supported"] != false {
		t.Fatalf("unsupported capability: %s %v", status.Body, err)
	}
	response = usageRequest(NewHandler("test-token", &fakeSites{}), "test-token")
	if response.Code != http.StatusNotImplemented {
		t.Fatalf("missing service response: %d %s", response.Code, response.Body)
	}
}

func TestWorkerUsageResponseAndCapability(t *testing.T) {
	service := &usageSites{fakeSites: &fakeSites{}, supported: true}
	service.inspect = func(context.Context) ([]sites.EnvironmentUsage, error) {
		return []sites.EnvironmentUsage{{Slug: "example", Environment: "development", Containers: 2, CPUPercent: 122.5, MemoryBytes: 3145728, MemoryLimitBytes: 2684354560}}, nil
	}
	handler := NewHandler("test-token", service)
	response := usageRequest(handler, "test-token")
	want := `{"environments":[{"slug":"example","environment":"development","containers":2,"cpu_percent":122.5,"memory_bytes":3145728,"memory_limit_bytes":2684354560}]}`
	if response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != want || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected usage: %d %s", response.Code, response.Body)
	}
	request := httptest.NewRequest(http.MethodGet, "/v1/worker", nil)
	request.Header.Set("Authorization", "Bearer test-token")
	status := httptest.NewRecorder()
	handler.ServeHTTP(status, request)
	var body map[string]any
	if err := json.Unmarshal(status.Body.Bytes(), &body); err != nil || body["usage_supported"] != true {
		t.Fatalf("missing capability: %s %v", status.Body, err)
	}
	service.inspect = func(context.Context) ([]sites.EnvironmentUsage, error) { return nil, nil }
	response = usageRequest(handler, "test-token")
	if strings.TrimSpace(response.Body.String()) != `{"environments":[]}` {
		t.Fatalf("empty response: %s", response.Body)
	}
}

func TestWorkerUsageRejectsConcurrentInspection(t *testing.T) {
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan *httptest.ResponseRecorder, 1)
	service := &usageSites{fakeSites: &fakeSites{}, supported: true}
	service.inspect = func(ctx context.Context) ([]sites.EnvironmentUsage, error) {
		close(entered)
		select {
		case <-release:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	handler := NewHandler("test-token", service)
	go func() { done <- usageRequest(handler, "test-token") }()
	<-entered
	response := usageRequest(handler, "test-token")
	if response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") != "1" {
		t.Errorf("concurrent inspection: %d %s", response.Code, response.Body)
	}
	close(release)
	if response := <-done; response.Code != http.StatusOK {
		t.Errorf("first inspection: %d %s", response.Code, response.Body)
	}
}
