package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/runtimerelease"
	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

type runtimeReleaseSites struct {
	*fakeSites
	inspect func(context.Context, string, string) (runtimerelease.Manifest, error)
	resolve func(context.Context, string) (sites.RuntimeReleaseCandidate, error)
}

func (s *runtimeReleaseSites) InspectRuntimeRelease(ctx context.Context, reference, version string) (runtimerelease.Manifest, error) {
	return s.inspect(ctx, reference, version)
}

func (s *runtimeReleaseSites) ResolveRuntimeRelease(ctx context.Context, version string) (sites.RuntimeReleaseCandidate, error) {
	return s.resolve(ctx, version)
}

func releaseRequest(handler http.Handler, body, token string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/v1/worker/runtime-releases/inspect", strings.NewReader(body))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestRuntimeReleaseInspectionAuthenticationAndFailures(t *testing.T) {
	calls := 0
	service := &runtimeReleaseSites{fakeSites: &fakeSites{}}
	service.inspect = func(_ context.Context, reference, version string) (runtimerelease.Manifest, error) {
		calls++
		if reference != "reference" || version != "v1.0.0" {
			return runtimerelease.Manifest{}, sites.ErrInvalid
		}
		return runtimerelease.Manifest{Version: version}, nil
	}
	handler := NewHandler("test-token", service)
	body := `{"reference":"reference","version":"v1.0.0"}`
	if response := releaseRequest(handler, body, ""); response.Code != http.StatusUnauthorized || calls != 0 {
		t.Fatalf("unauthorized inspection: %d", response.Code)
	}
	for _, invalid := range []string{`{"unknown":true}`, body + `{}`, `{"reference":"bad"}`} {
		if response := releaseRequest(handler, invalid, "test-token"); response.Code != http.StatusBadRequest {
			t.Fatalf("invalid inspection: %d %s", response.Code, response.Body)
		}
	}
	response := releaseRequest(handler, body, "test-token")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"version":"v1.0.0"`) || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("inspection: %d %s", response.Code, response.Body)
	}
	service.inspect = func(context.Context, string, string) (runtimerelease.Manifest, error) {
		return runtimerelease.Manifest{}, errors.New("private engine output")
	}
	response = releaseRequest(handler, body, "test-token")
	if response.Code != http.StatusServiceUnavailable || strings.Contains(response.Body.String(), "private engine output") {
		t.Fatalf("unsafe failure: %d %s", response.Code, response.Body)
	}
	if response := releaseRequest(NewHandler("test-token", &fakeSites{}), body, "test-token"); response.Code != http.StatusNotImplemented {
		t.Fatalf("unsupported inspection: %d", response.Code)
	}
}

func TestRuntimeReleaseInspectionIsExclusive(t *testing.T) {
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan *httptest.ResponseRecorder, 1)
	service := &runtimeReleaseSites{fakeSites: &fakeSites{}}
	service.inspect = func(ctx context.Context, _, _ string) (runtimerelease.Manifest, error) {
		close(entered)
		select {
		case <-release:
			return runtimerelease.Manifest{}, nil
		case <-ctx.Done():
			return runtimerelease.Manifest{}, ctx.Err()
		}

	}
	handler := NewHandler("test-token", service)
	body := `{"reference":"reference","version":"v1.0.0"}`
	go func() { done <- releaseRequest(handler, body, "test-token") }()
	<-entered
	response := releaseRequest(handler, body, "test-token")
	if response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") != "1" {
		t.Errorf("concurrent inspection: %d %s", response.Code, response.Body)
	}
	close(release)
	if response := <-done; response.Code != http.StatusOK {
		t.Errorf("first inspection: %d %s", response.Code, response.Body)
	}
}

func TestRuntimeReleaseResolutionReturnsExactDigest(t *testing.T) {
	service := &runtimeReleaseSites{fakeSites: &fakeSites{}}
	service.resolve = func(_ context.Context, version string) (sites.RuntimeReleaseCandidate, error) {
		if version != "v1.0.0" {
			return sites.RuntimeReleaseCandidate{}, sites.ErrInvalid
		}
		return sites.RuntimeReleaseCandidate{Reference: "pinned-reference", Manifest: runtimerelease.Manifest{Version: version}}, nil
	}
	handler := NewHandler("test-token", service)
	for _, tc := range []struct {
		body string
		code int
	}{
		{`{"version":"invalid"}`, http.StatusBadRequest},
		{`{"version":"v1.0.0","extra":true}`, http.StatusBadRequest},
		{`{"version":"v1.0.0"}`, http.StatusOK},
	} {
		request := httptest.NewRequest(http.MethodPost, "/v1/worker/runtime-releases/resolve", strings.NewReader(tc.body))
		request.Header.Set("Authorization", "Bearer test-token")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != tc.code || (tc.code == http.StatusOK && !strings.Contains(response.Body.String(), `"reference":"pinned-reference"`)) {
			t.Errorf("resolve: %d %s", response.Code, response.Body)
		}
	}
}
