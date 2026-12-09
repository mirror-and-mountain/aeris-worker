package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

type runtimeUpgradeSites struct {
	*fakeSites
	starts     int
	recoveries int
}

func (s *runtimeUpgradeSites) RuntimeUpgradeSupported() bool { return true }

func (s *runtimeUpgradeSites) StartRuntimeUpgrade(_ context.Context, slug, id, reference, version string) (sites.RuntimeUpgradeStatus, error) {
	s.starts++
	return sites.RuntimeUpgradeStatus{SiteSlug: slug, OperationID: id, Reference: reference, Version: version, State: "queued"}, nil
}

func (s *runtimeUpgradeSites) RuntimeUpgrade(slug, id string) (sites.RuntimeUpgradeStatus, error) {
	return sites.RuntimeUpgradeStatus{SiteSlug: slug, OperationID: id, State: "failed"}, nil
}

func (s *runtimeUpgradeSites) RecoverRuntimeUpgrade(slug, id, recoveryID string, confirmed bool) (sites.RuntimeUpgradeStatus, error) {
	s.recoveries++
	if recoveryID == "" || !confirmed {
		return sites.RuntimeUpgradeStatus{}, sites.ErrInvalid
	}
	return sites.RuntimeUpgradeStatus{SiteSlug: slug, OperationID: id, State: "queued"}, nil
}

func TestRuntimeUpgradeAPIMustBeAuthenticatedAndConfirmed(t *testing.T) {
	service := &runtimeUpgradeSites{fakeSites: &fakeSites{}}
	handler := NewHandler("test-token", service)
	base := "/v1/sites/example/runtime-upgrades"
	for _, spec := range []struct {
		method, path, body, token string
		code                      int
	}{
		{http.MethodPost, base, `{"operation_id":"id","reference":"digest","version":"v1","confirmed":true}`, "", http.StatusUnauthorized},
		{http.MethodPost, base, `{"operation_id":"id","reference":"digest","version":"v1"}`, "test-token", http.StatusBadRequest},
		{http.MethodPost, base, `{"operation_id":"id","reference":"digest","version":"v1","confirmed":true,"extra":1}`, "test-token", http.StatusBadRequest},
		{http.MethodPost, base, `{"operation_id":"id","reference":"digest","version":"v1","confirmed":true}`, "test-token", http.StatusAccepted},
		{http.MethodGet, base + "/id", "", "test-token", http.StatusOK},
		{http.MethodPost, base + "/id/recovery", `{"recovery_id":"next"}`, "test-token", http.StatusBadRequest},
		{http.MethodPost, base + "/id/recovery", `{"recovery_id":"next","confirmed":true}`, "test-token", http.StatusAccepted},
	} {
		request := httptest.NewRequest(spec.method, spec.path, strings.NewReader(spec.body))
		if spec.token != "" {
			request.Header.Set("Authorization", "Bearer "+spec.token)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != spec.code {
			t.Fatalf("%s %s returned %d: %s", spec.method, spec.path, response.Code, response.Body)
		}
	}
	if service.starts != 1 || service.recoveries != 1 {
		t.Fatalf("unconfirmed operations reached the worker: %d starts, %d recoveries", service.starts, service.recoveries)
	}
}
