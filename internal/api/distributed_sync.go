package api

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

type distributedSyncService interface {
	AcquireDistributedSyncFence(string, sites.DistributedSyncFenceRequest) (sites.DistributedSyncFenceStatus, error)
	CancelDistributedSync(string, sites.DistributedSyncFenceRequest) (sites.DistributedSyncFenceStatus, error)
	ReleaseDistributedSyncFence(string, sites.DistributedSyncFenceRequest, bool) (sites.DistributedSyncFenceStatus, error)
	DistributedSyncStatus(string, sites.DistributedSyncFenceRequest) (sites.DistributedSyncExportStatus, error)
	StartDistributedSyncSafetyBackup(string, string, sites.DistributedSyncFenceRequest) (sites.BackupStatus, error)
	ExportDistributedSync(string, sites.DistributedSyncFenceRequest) (sites.DistributedSyncExportStatus, error)
	StartDistributedSyncImport(string, sites.DistributedSyncFenceRequest) (sites.DistributedSyncExportStatus, error)
	OpenDistributedSyncBundleByID(string, string) (io.ReadCloser, sites.DistributedSyncExportStatus, error)
	UploadDistributedSyncBundleByID(string, string, int64, string, io.Reader) (sites.DistributedSyncExportStatus, error)
}

type themeSeedService interface {
	ExportThemeSeed(string, sites.DistributedSyncFenceRequest) (sites.DistributedSyncExportStatus, error)
	CancelThemeSeedUpload(sites.RestoreReceipt) (bool, error)
}

type themeSeedGroupCapabilities interface {
	ThemeSeedGroupSupported() bool
}

func decodeDistributedSyncJSON(w http.ResponseWriter, r *http.Request, request any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(request) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		http.Error(w, "Invalid JSON request", http.StatusBadRequest)
		return false
	}
	return true
}

func registerDistributedSyncRoutes(mux *http.ServeMux, authorized func(http.HandlerFunc) http.HandlerFunc, service SiteService) {
	getService := func(w http.ResponseWriter) (distributedSyncService, bool) {
		sync, ok := service.(distributedSyncService)
		if !ok {
			http.Error(w, "Distributed synchronization unavailable", http.StatusServiceUnavailable)
		}
		return sync, ok
	}
	for _, action := range []string{"fence", "cancel", "status", "export", "import"} {
		mux.HandleFunc("POST /v1/sites/{slug}/distributed-sync/"+action, authorized(func(w http.ResponseWriter, r *http.Request) {
			sync, ok := getService(w)
			if !ok {
				return
			}
			var request sites.DistributedSyncFenceRequest
			if !decodeDistributedSyncJSON(w, r, &request) {
				return
			}
			var result any
			var err error
			switch action {
			case "fence":
				result, err = sync.AcquireDistributedSyncFence(r.PathValue("slug"), request)
			case "cancel":
				result, err = sync.CancelDistributedSync(r.PathValue("slug"), request)
			case "status":
				result, err = sync.DistributedSyncStatus(r.PathValue("slug"), request)
			case "export":
				result, err = sync.ExportDistributedSync(r.PathValue("slug"), request)
			case "import":
				result, err = sync.StartDistributedSyncImport(r.PathValue("slug"), request)
			}
			if err != nil {
				siteError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, result)
		}))
	}
	mux.HandleFunc("POST /v1/sites/{slug}/distributed-sync/seed-export", authorized(func(w http.ResponseWriter, r *http.Request) {
		seed, ok := service.(themeSeedService)
		if !ok {
			http.Error(w, "Theme seed export unavailable", http.StatusServiceUnavailable)
			return
		}
		var request sites.DistributedSyncFenceRequest
		if !decodeDistributedSyncJSON(w, r, &request) {
			return
		}
		result, err := seed.ExportThemeSeed(r.PathValue("slug"), request)
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}))
	mux.HandleFunc("POST /v1/restores/{operation}/seed-cancel", authorized(func(w http.ResponseWriter, r *http.Request) {
		seed, ok := service.(themeSeedService)
		if !ok {
			http.Error(w, "Theme seed cancellation unavailable", http.StatusServiceUnavailable)
			return
		}
		var receipt sites.RestoreReceipt
		if !decodeDistributedSyncJSON(w, r, &receipt) {
			return
		}
		if receipt.OperationID != r.PathValue("operation") {
			http.Error(w, "Invalid operation identity", http.StatusBadRequest)
			return
		}
		active, err := seed.CancelThemeSeedUpload(receipt)
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"operation_id": receipt.OperationID, "active": active})
	}))
	mux.HandleFunc("POST /v1/sites/{slug}/distributed-sync/release", authorized(func(w http.ResponseWriter, r *http.Request) {
		sync, ok := getService(w)
		if !ok {
			return
		}
		var request struct {
			Fence     sites.DistributedSyncFenceRequest `json:"fence"`
			Inspected bool                              `json:"inspected"`
		}
		if !decodeDistributedSyncJSON(w, r, &request) {
			return
		}
		result, err := sync.ReleaseDistributedSyncFence(r.PathValue("slug"), request.Fence, request.Inspected)
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}))
	mux.HandleFunc("POST /v1/sites/{slug}/distributed-sync/safety-backup", authorized(func(w http.ResponseWriter, r *http.Request) {
		sync, ok := getService(w)
		if !ok {
			return
		}
		var request struct {
			Fence    sites.DistributedSyncFenceRequest `json:"fence"`
			BackupID string                            `json:"backup_id"`
		}
		if !decodeDistributedSyncJSON(w, r, &request) {
			return
		}
		result, err := sync.StartDistributedSyncSafetyBackup(r.PathValue("slug"), request.BackupID, request.Fence)
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, result)
	}))
	mux.HandleFunc("GET /v1/sites/{slug}/distributed-sync/{operation}/bundle", authorized(func(w http.ResponseWriter, r *http.Request) {
		sync, ok := getService(w)
		if !ok {
			return
		}
		bundle, status, err := sync.OpenDistributedSyncBundleByID(r.PathValue("slug"), r.PathValue("operation"))
		if err != nil {
			siteError(w, err)
			return
		}
		defer bundle.Close()
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Content-Length", strconv.FormatInt(status.Size, 10))
		w.Header().Set("Cache-Control", "no-store")
		if _, err := io.Copy(w, bundle); err != nil {
			slog.Error("distributed synchronization transfer interrupted", "operation", status.OperationID, "error", err)
		}
	}))
	mux.HandleFunc("PUT /v1/sites/{slug}/distributed-sync/{operation}/bundle", authorized(func(w http.ResponseWriter, r *http.Request) {
		sync, ok := getService(w)
		if !ok {
			return
		}
		size, err := strconv.ParseInt(r.Header.Get("X-Backup-Size"), 10, 64)
		if err != nil || size <= 0 || size > sites.MaxRestoreBundleSize {
			http.Error(w, "Invalid bundle size", http.StatusBadRequest)
			return
		}
		result, err := sync.UploadDistributedSyncBundleByID(r.PathValue("slug"), r.PathValue("operation"), size, r.Header.Get("X-Backup-SHA256"), r.Body)
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}))
}
