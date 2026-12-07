package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/runtimerelease"
	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

type runtimeDefaultSites struct {
	*fakeSites
	snapshot *runtimerelease.Snapshot
}

func (s *runtimeDefaultSites) DefaultRuntimeRelease() (*runtimerelease.Snapshot, error) {
	return s.snapshot, nil
}

func (s *runtimeDefaultSites) SetDefaultRuntimeRelease(_ context.Context, reference, version string) (*runtimerelease.Snapshot, error) {
	if reference != "pinned" || version != "v1.0.0" {
		return nil, sites.ErrInvalid
	}
	s.snapshot = &runtimerelease.Snapshot{Reference: reference, Manifest: runtimerelease.Manifest{Version: version}}
	return s.snapshot, nil
}

func TestRuntimeDefaultRequiresExplicitAuthenticatedSelection(t *testing.T) {
	service := &runtimeDefaultSites{fakeSites: &fakeSites{}}
	handler := NewHandler("test-token", service)
	request := httptest.NewRequest(http.MethodPut, "/v1/worker/runtime-default", strings.NewReader(`{"reference":"pinned","version":"v1.0.0"}`))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized || service.snapshot != nil {
		t.Fatal("unauthenticated default selection was accepted")
	}
	for _, tc := range []struct {
		body string
		code int
	}{
		{`{"reference":"wrong","version":"v1.0.0"}`, http.StatusBadRequest},
		{`{"reference":"pinned","version":"v1.0.0","extra":true}`, http.StatusBadRequest},
		{`{"reference":"pinned","version":"v1.0.0"}`, http.StatusOK},
	} {
		request = httptest.NewRequest(http.MethodPut, "/v1/worker/runtime-default", strings.NewReader(tc.body))
		request.Header.Set("Authorization", "Bearer test-token")
		response = httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != tc.code {
			t.Errorf("selection returned %d: %s", response.Code, response.Body)
		}
	}
	request = httptest.NewRequest(http.MethodGet, "/v1/worker/runtime-default", nil)
	request.Header.Set("Authorization", "Bearer test-token")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var body struct {
		Release runtimerelease.Snapshot `json:"release"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil ||
		body.Release.Reference != "pinned" || body.Release.Manifest.Version != "v1.0.0" {
		t.Fatalf("default status: %d %s", response.Code, response.Body)
	}
}
