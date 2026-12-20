package api

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

type resourceHoldService interface {
	CreateResourceHold(sites.ResourceHoldRequest) (sites.ResourceHold, error)
	ResourceHold(string) (sites.ResourceHold, error)
	ReleaseResourceHold(string) error
}

type resourceHoldRenewalService interface {
	RenewResourceHold(string, sites.ResourceHoldRenewal) (sites.ResourceHold, error)
}

func registerResourceHoldRoutes(mux *http.ServeMux, authorize func(http.HandlerFunc) http.HandlerFunc, service SiteService) {
	mux.HandleFunc("POST /v1/resource-holds", authorize(func(w http.ResponseWriter, r *http.Request) {
		holds, ok := service.(resourceHoldService)
		if !ok {
			http.Error(w, "Capacity holds are unavailable", http.StatusServiceUnavailable)
			return
		}
		var request sites.ResourceHoldRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		hold, err := holds.CreateResourceHold(request)
		if err != nil {
			resourceAdmissionError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, hold)
	}))
	mux.HandleFunc("GET /v1/resource-holds/{hold}", authorize(func(w http.ResponseWriter, r *http.Request) {
		holds, ok := service.(resourceHoldService)
		if !ok {
			http.Error(w, "Capacity holds are unavailable", http.StatusServiceUnavailable)
			return
		}
		hold, err := holds.ResourceHold(r.PathValue("hold"))
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, hold)
	}))
	mux.HandleFunc("POST /v1/resource-holds/{hold}/renew", authorize(func(w http.ResponseWriter, r *http.Request) {
		holds, ok := service.(resourceHoldRenewalService)
		if !ok {
			http.Error(w, "Capacity hold renewal is unavailable", http.StatusServiceUnavailable)
			return
		}
		var request sites.ResourceHoldRenewal
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		hold, err := holds.RenewResourceHold(r.PathValue("hold"), request)
		if err != nil {
			resourceAdmissionError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, hold)
	}))
	mux.HandleFunc("DELETE /v1/resource-holds/{hold}", authorize(func(w http.ResponseWriter, r *http.Request) {
		holds, ok := service.(resourceHoldService)
		if !ok {
			http.Error(w, "Capacity holds are unavailable", http.StatusServiceUnavailable)
			return
		}
		if err := holds.ReleaseResourceHold(r.PathValue("hold")); err != nil {
			siteError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
}
