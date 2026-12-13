package api

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

type heldCapacitySites struct{ fakeSites }

func (*heldCapacitySites) CreateResourceHold(request sites.ResourceHoldRequest) (sites.ResourceHold, error) {
	if request.ID == "" {
		return sites.ResourceHold{}, sites.ErrInvalid
	}
	return sites.ResourceHold{ID: request.ID}, nil
}

func (*heldCapacitySites) ResourceHold(id string) (sites.ResourceHold, error) {
	return sites.ResourceHold{ID: id}, nil
}

func (*heldCapacitySites) ReleaseResourceHold(string) error {
	return nil
}

func TestResourceHoldRoutesAuthenticateAndRejectUnknownOrTrailingJSON(t *testing.T) {
	handler := NewHandler("test-token", &heldCapacitySites{})
	for _, spec := range []struct {
		method, path, body string
		want               int
	}{
		{"POST", "/v1/resource-holds", `{"id":"0123456789abcdef0123456789abcdef"}`, 201},
		{"POST", "/v1/resource-holds", `{"id":"hold","unknown":true}`, 400},
		{"POST", "/v1/resource-holds", `{"id":"hold"} {}`, 400},
		{"POST", "/v1/resource-holds", `{}`, 400},
		{"GET", "/v1/resource-holds/0123456789abcdef0123456789abcdef", "", 200},
		{"DELETE", "/v1/resource-holds/0123456789abcdef0123456789abcdef", "", 204},
	} {
		for _, authenticated := range []bool{false, true} {
			request := httptest.NewRequest(spec.method, spec.path, strings.NewReader(spec.body))
			if authenticated {
				request.Header.Set("Authorization", "Bearer test-token")
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			want := spec.want
			if !authenticated {
				want = 401
			}
			if response.Code != want {
				t.Fatalf("%s %s authenticated=%v: %d %s", spec.method, spec.path, authenticated, response.Code, response.Body.String())
			}
		}
	}
}
