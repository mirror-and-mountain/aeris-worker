package api

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

type uptimeService interface {
	ConfigureUptime(string, sites.UptimeRequest) (sites.UptimeStatus, error)
}

func registerUptimeRoutes(mux *http.ServeMux, authorized func(http.HandlerFunc) http.HandlerFunc, service SiteService) {
	mux.HandleFunc("PUT /v1/sites/{slug}/uptime", authorized(func(w http.ResponseWriter, r *http.Request) {
		monitor, ok := service.(uptimeService)
		if !ok {
			http.Error(w, "Down detection is unavailable; update the worker", http.StatusServiceUnavailable)
			return
		}
		var request sites.UptimeRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		status, err := monitor.ConfigureUptime(r.PathValue("slug"), request)
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, status)
	}))
}
