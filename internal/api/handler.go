package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/runtimerelease"
	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

type SiteService interface {
	Create(sites.Request) (sites.Site, error)
	Get(string) (sites.Site, error)
	List() ([]sites.Site, error)
	Operate(string, string) (sites.Site, error)
	RefreshWordPressInformation(string) (sites.Site, error)
	CreateWordPressAdministrator(string, sites.WordPressAdministratorRequest) error
	Purge(string, string) error
	SSHStatus(string) (sites.SSHStatus, error)
	ConfigureSSH(string, sites.SSHRequest) (sites.SSHStatus, error)
	DisableSSH(string) (sites.SSHStatus, error)
	ReleaseManagedIngress(string, string, bool) error
	UpdateAddress(string, string, string) (sites.Site, error)
	StartEnvironmentSync(string, sites.EnvironmentSyncRequest) (sites.EnvironmentSyncStatus, error)
	EnvironmentSyncStatus(string, string) (sites.EnvironmentSyncStatus, error)
	RestoreEnvironmentSync(string, string) (sites.EnvironmentSyncStatus, error)
	CancelEnvironmentSync(string, string, sites.EnvironmentSyncCancelRequest) (sites.EnvironmentSyncStatus, error)
}

type backupService interface {
	StartBackup(string, string) (sites.BackupStatus, error)
	BackupStatus(string, string) (sites.BackupStatus, error)
	OpenBackup(string, string) (*os.File, sites.BackupStatus, error)
	DeleteBackup(string, string) error
}

type backupOptionsService interface {
	StartBackupWithOptions(string, string, bool) (sites.BackupStatus, error)
}

type restoreService interface {
	UploadRestore(string, int64, string, io.Reader) (sites.RestoreReceipt, error)
	DeleteRestoreBundle(string) error
	StartRestore(string, sites.RestoreRequest) (sites.RestoreStatus, error)
	RestoreStatus(string, string) (sites.RestoreStatus, error)
}

type demoRestoreService interface {
	DemoRestoreSupported() bool
	StartDemoRestore(string, sites.DemoRestoreRequest) (sites.RestoreStatus, error)
}

type backupRestoreCapabilities interface {
	RestoreSupported() bool
	BackupKeepStoppedSupported() bool
}

type externalRestoreCapabilities interface {
	ExternalRestoreSupported() bool
}

type restoreResourceHoldCapabilities interface {
	RestoreResourceHoldsSupported() bool
}

type environmentTableService interface {
	EnvironmentTables(string, string) ([]string, error)
	SiteTables(string) ([]string, error)
}

type selectiveSyncCapabilities interface {
	SelectiveSyncSupported() bool
}

type retainedSyncCancellationCapabilities interface {
	RetainedSyncCancellationSupported() bool
}

type resourceService interface {
	ResourceStatus() (sites.ResourceStatus, error)
	UpdateResources(string, sites.ResourceAllocation) (sites.Site, error)
}

type analyticsService interface {
	UpdateAnalytics(string, sites.Analytics) (sites.Site, error)
}

type hostingSizeService interface {
	UpdateHostingSize(string, string, sites.ResourceAllocation) (sites.Site, error)
}

type usageService interface {
	UsageSupported() bool
	InspectUsage(context.Context) ([]sites.EnvironmentUsage, error)
}

type runtimeReleaseInspector interface {
	InspectRuntimeRelease(context.Context, string, string) (runtimerelease.Manifest, error)
}

type runtimeReleaseResolver interface {
	ResolveRuntimeRelease(context.Context, string) (sites.RuntimeReleaseCandidate, error)
}

type runtimeDefaultService interface {
	DefaultRuntimeRelease() (*runtimerelease.Snapshot, error)
	SetDefaultRuntimeRelease(context.Context, string, string) (*runtimerelease.Snapshot, error)
}

type runtimeUpgradeService interface {
	RuntimeUpgradeSupported() bool
	StartRuntimeUpgrade(context.Context, string, string, string, string) (sites.RuntimeUpgradeStatus, error)
	RuntimeUpgrade(string, string) (sites.RuntimeUpgradeStatus, error)
	RecoverRuntimeUpgrade(string, string, string, bool) (sites.RuntimeUpgradeStatus, error)
}

type emergencySiteService interface {
	EmergencyStop(string, string) error
	TrackSiteRequest(string) (func(), error)
}

type emergencyInspectionService interface {
	InspectEmergency(string) (sites.EmergencyProof, error)
	ReleaseEmergency(string, sites.EmergencyProof) error
}

type runtimeCancellationService interface {
	ReleaseEmergencyWithRuntimeCancellations(string, sites.EmergencyProof, []string) error
}

type demoCleanupService interface {
	TrackSiteCleanup(string) (func(), error)
}

type UpdateStatus struct {
	State   string  `json:"state"`
	Version *string `json:"version"`
	Error   *string `json:"error"`
}

type WorkerUpdateService interface {
	WorkerVersion() string
	UpdateSupport() (bool, string)
	UpdateStatus() UpdateStatus
	RequestUpdate(string) error
}

type UpdateBusyService interface {
	UpdateBusy() (bool, error)
}

func updateBlocksMutations(status UpdateStatus) bool {
	return status.State == "accepted" || status.State == "running" ||
		(status.State == "failed" && status.Version == nil)
}

var (
	ErrUpdatesUnavailable = errors.New("remote updates are unavailable")
	ErrUpdateBusy         = errors.New("worker is busy")
	ErrInvalidUpdate      = errors.New("invalid update version")
)

type MutationGate struct {
	mu       sync.Mutex
	active   int
	blocked  bool
	starting bool
	updater  WorkerUpdateService
}

func NewMutationGate(updater WorkerUpdateService) *MutationGate {
	return &MutationGate{updater: updater}
}

func (g *MutationGate) setUpdater(updater WorkerUpdateService) {
	g.mu.Lock()
	g.updater = updater
	g.mu.Unlock()
}

func (g *MutationGate) observeUpdate(active bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if active {
		g.blocked = true
		g.starting = false
	} else if !g.starting {
		g.blocked = false
	}
}

func (g *MutationGate) enter() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.blocked {
		return false
	}
	g.active++
	return true
}

func (g *MutationGate) leave() {
	g.mu.Lock()
	g.active--
	g.mu.Unlock()
}

func (g *MutationGate) block() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.blocked || g.active != 0 {
		return false
	}
	g.blocked = true
	g.starting = true
	return true
}

func (g *MutationGate) accepted() {
	g.mu.Lock()
	g.starting = false
	g.blocked = true
	g.mu.Unlock()
}

func (g *MutationGate) unblock() {
	g.mu.Lock()
	g.blocked = false
	g.starting = false
	g.mu.Unlock()
}

func (g *MutationGate) Enter() bool {
	g.mu.Lock()
	updater := g.updater
	g.mu.Unlock()
	updateActive := updater != nil && updateBlocksMutations(updater.UpdateStatus())
	g.observeUpdate(updateActive)
	if updateActive {
		return false
	}
	return g.enter()
}

func (g *MutationGate) Leave() {
	g.leave()
}

func (g *MutationGate) BlockForUpdate() bool {
	g.mu.Lock()
	updater := g.updater
	g.mu.Unlock()
	updateActive := updater != nil && updateBlocksMutations(updater.UpdateStatus())
	g.observeUpdate(updateActive)
	if updateActive {
		return false
	}
	return g.block()
}

func (g *MutationGate) UpdateAccepted() {
	g.accepted()
}

func (g *MutationGate) Unblock() {
	g.unblock()
}

type gateAwareHandler struct {
	http.Handler
	gate *MutationGate
}

func (h *gateAwareHandler) MutationGate() *MutationGate {
	return h.gate
}

func NewHandler(token string, service SiteService, worker ...WorkerUpdateService) http.Handler {
	var updater WorkerUpdateService
	if len(worker) > 0 {
		updater = worker[0]
	}
	return NewHandlerWithGate(token, service, updater, NewMutationGate(updater))
}

func NewHandlerWithGate(token string, service SiteService, updater WorkerUpdateService, gate *MutationGate) http.Handler {
	mux := http.NewServeMux()
	if gate == nil {
		gate = NewMutationGate(updater)
	} else {
		gate.setUpdater(updater)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	authorized := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			provided, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			expectedHash := sha256.Sum256([]byte(token))
			providedHash := sha256.Sum256([]byte(provided))
			if !ok || token == "" || subtle.ConstantTimeCompare(expectedHash[:], providedHash[:]) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}
			if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch || r.Method == http.MethodDelete {
				if r.Method == http.MethodPost && r.URL.Path == "/v1/sites/"+r.PathValue("slug")+"/abort" {
					next(w, r)
					return
				}
				if r.Method == http.MethodPost && r.URL.Path == "/v1/worker/updates" {
					next(w, r)
					return
				}
				if !gate.Enter() {
					http.Error(w, "Worker update in progress", http.StatusConflict)
					return
				}
				defer gate.Leave()
				if slug := r.PathValue("slug"); slug != "" && r.URL.Path != "/v1/sites/"+slug+"/abort/release" {
					if emergency, ok := service.(emergencySiteService); ok {
						track := emergency.TrackSiteRequest
						if cleanup, ok := service.(demoCleanupService); ok && r.Method == http.MethodDelete &&
							(r.URL.Path == "/v1/sites/"+slug || r.URL.Path == "/v1/sites/"+slug+"/ingress") {
							track = cleanup.TrackSiteCleanup
						}
						finish, err := track(slug)
						if err != nil {
							siteError(w, err)
							return
						}
						defer finish()
					}
				}
			}
			next(w, r)
		}
	}
	registerThemeEditorRoutes(mux, authorized, service)
	registerDistributedSyncRoutes(mux, authorized, service)
	registerUptimeRoutes(mux, authorized, service)
	usageInProgress := make(chan struct{}, 1)
	runtimeReleaseInProgress := make(chan struct{}, 1)
	mux.HandleFunc("GET /v1/worker", authorized(func(w http.ResponseWriter, _ *http.Request) {
		_, hasTables := service.(environmentTableService)
		capabilities, hasSyncCapabilities := service.(selectiveSyncCapabilities)
		nativeSync := hasTables && hasSyncCapabilities && capabilities.SelectiveSyncSupported()
		retainedCancellation, hasRetainedCancellation := service.(retainedSyncCancellationCapabilities)
		_, hasDistributedSync := service.(distributedSyncService)
		_, hasThemeSeed := service.(themeSeedService)
		themeSeedGroup, hasThemeSeedGroup := service.(themeSeedGroupCapabilities)
		_, hasRestore := service.(restoreService)
		demoRestore, hasDemoRestore := service.(demoRestoreService)
		_, hasDevelopmentSSH := service.(developmentSSHService)
		response := map[string]any{
			"service": "aeris-worker", "api_version": "1", "restores_supported": false, "external_restore_supported": false,
			"restore_resource_holds_supported": false,
			"resource_hold_renewal_supported":  false,
			"demo_restore_supported":           hasRestore && hasDemoRestore && demoRestore.DemoRestoreSupported(),
			"backup_keep_stopped_supported":    false, "environment_sync_supported": nativeSync,
			"selective_sync_supported":             nativeSync,
			"retained_sync_cancellation_supported": nativeSync && hasRetainedCancellation && retainedCancellation.RetainedSyncCancellationSupported(),
			"distributed_sync_supported":           nativeSync && hasDistributedSync,
			"theme_seed_supported":                 nativeSync && hasDistributedSync && hasThemeSeed && hasRestore,
			"theme_seed_group_supported":           nativeSync && hasDistributedSync && hasThemeSeed && hasRestore && hasThemeSeedGroup && themeSeedGroup.ThemeSeedGroupSupported(),
			"theme_editor_supported":               false,
			"development_ssh_supported":            hasDevelopmentSSH,
			"environment_ssh_supported":            hasDevelopmentSSH,
		}
		usage, hasUsage := service.(usageService)
		response["usage_supported"] = hasUsage && usage.UsageSupported()
		_, response["runtime_release_inspection_supported"] = service.(runtimeReleaseInspector)
		_, response["runtime_release_resolution_supported"] = service.(runtimeReleaseResolver)
		_, response["runtime_default_supported"] = service.(runtimeDefaultService)
		runtimeUpgrade, hasRuntimeUpgrade := service.(runtimeUpgradeService)
		response["runtime_upgrade_supported"] = hasRuntimeUpgrade && runtimeUpgrade.RuntimeUpgradeSupported()
		_, response["uptime_supported"] = service.(uptimeService)
		_, response["emergency_stop_supported"] = service.(emergencySiteService)
		_, response["emergency_release_supported"] = service.(emergencyInspectionService)
		if resources, ok := service.(resourceService); ok {
			status, err := resources.ResourceStatus()
			if err != nil {
				status.Configured = false
				status.Remaining = sites.ServiceLimit{}
				status.Error = "Resource reservations could not be verified; placement is disabled."
			}
			response["resources"] = status
		}
		if editor, ok := service.(themeEditorService); ok {
			response["theme_editor_supported"] = editor.ThemeEditorSupported()
		}
		if nativeSync {
			response["environment_sync_version"] = 1
			response["selective_sync_version"] = 1
			syncSchema := map[string]any{
				"type": "object", "additionalProperties": false,
				"required": []string{"operation_id", "source", "destination", "selection"},
				"properties": map[string]any{
					"operation_id": map[string]any{"type": "string", "format": "uuid"},
					"source":       map[string]any{"type": "string", "enum": []string{"development", "staging", "production"}},
					"destination":  map[string]any{"type": "string", "enum": []string{"development", "staging", "production"}, "description": "Must differ from source."},
					"selection": map[string]any{
						"type": "object", "additionalProperties": false,
						"required": []string{"theme", "plugins", "uploads", "database", "tables"},
						"properties": map[string]any{
							"theme":   map[string]any{"type": "boolean"},
							"plugins": map[string]any{"type": "boolean"},
							"uploads": map[string]any{"type": "boolean"},
							"database": map[string]any{
								"type": "boolean", "description": "true selects the full database; mutually exclusive with non-empty tables.",
							},
							"tables": map[string]any{
								"type": "array", "maxItems": 500, "uniqueItems": true,
								"items": map[string]any{"type": "string", "pattern": "^[A-Za-z0-9_]{1,64}$", "description": "Exact prefixed name returned by GET /v1/sites/{slug}/tables."},
							},
						},
						"allOf": []any{
							map[string]any{"not": map[string]any{
								"required":   []string{"database", "tables"},
								"properties": map[string]any{"database": map[string]any{"const": true}, "tables": map[string]any{"minItems": 1}},
							}},
							map[string]any{"anyOf": []any{
								map[string]any{"properties": map[string]any{"theme": map[string]any{"const": true}}},
								map[string]any{"properties": map[string]any{"plugins": map[string]any{"const": true}}},
								map[string]any{"properties": map[string]any{"uploads": map[string]any{"const": true}}},
								map[string]any{"properties": map[string]any{"database": map[string]any{"const": true}}},
								map[string]any{"properties": map[string]any{"tables": map[string]any{"minItems": 1}}},
							}},
						},
					},
				},
			}
			response["environment_sync_request_schema"] = syncSchema
			response["selective_sync_request_schema"] = syncSchema
			response["environment_tables_endpoint"] = "/v1/sites/{slug}/tables"
			response["environment_tables_endpoint_legacy"] = "/v1/sites/{root_slug}/environment-tables?environment={environment}"
			response["environment_tables_response_schema"] = map[string]any{
				"type": "object", "required": []string{"tables"}, "properties": map[string]any{
					"tables": map[string]any{"type": "array", "maxItems": 500, "items": map[string]any{"type": "string", "pattern": "^[A-Za-z0-9_]{1,64}$"}},
				},
			}
		}
		if capabilities, ok := service.(backupRestoreCapabilities); ok {
			_, hasRestores := service.(restoreService)
			_, hasBackups := service.(backupOptionsService)
			_, hasBackupService := service.(backupService)
			response["restores_supported"] = hasRestores && capabilities.RestoreSupported()
			response["backup_keep_stopped_supported"] = hasBackups && hasBackupService && capabilities.BackupKeepStoppedSupported()
		}
		if capabilities, ok := service.(externalRestoreCapabilities); ok {
			_, hasRestores := service.(restoreService)
			response["external_restore_supported"] = hasRestores && capabilities.ExternalRestoreSupported()
		}
		if capabilities, ok := service.(restoreResourceHoldCapabilities); ok {
			_, hasRestores := service.(restoreService)
			_, hasHolds := service.(resourceHoldService)
			response["restore_resource_holds_supported"] = hasRestores && hasHolds && capabilities.RestoreResourceHoldsSupported()
		}
		_, hasHolds := service.(resourceHoldService)
		_, hasHoldRenewal := service.(resourceHoldRenewalService)
		response["resource_hold_renewal_supported"] = hasHolds && hasHoldRenewal
		if updater != nil {
			supported, reason := updater.UpdateSupport()
			response["version"] = updater.WorkerVersion()
			response["updates_supported"] = supported
			if reason != "" {
				response["updates_unavailable_reason"] = reason
			}
		} else {
			response["version"] = ""
			response["updates_supported"] = false
			response["updates_unavailable_reason"] = "Updates from the portal require a managed worker installation. Development workers running directly from source are updated from their source checkout."
		}
		writeJSON(w, http.StatusOK, response)
	}))
	mux.HandleFunc("GET /v1/worker/usage", authorized(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		usage, ok := service.(usageService)
		if !ok || !usage.UsageSupported() {
			writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "usage_unsupported"})
			return
		}
		select {
		case usageInProgress <- struct{}{}:
			defer func() { <-usageInProgress }()
		default:
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "usage_busy"})
			return
		}
		rows, err := usage.InspectUsage(r.Context())
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "usage_unavailable"})
			return
		}
		if rows == nil {
			rows = []sites.EnvironmentUsage{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"environments": rows})
	}))
	mux.HandleFunc("GET /v1/worker/updates", authorized(func(w http.ResponseWriter, _ *http.Request) {
		if updater == nil {
			writeJSON(w, http.StatusOK, UpdateStatus{State: "idle"})
			return
		}
		writeJSON(w, http.StatusOK, updater.UpdateStatus())
	}))
	mux.HandleFunc("POST /v1/worker/runtime-releases/inspect", authorized(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		inspector, ok := service.(runtimeReleaseInspector)
		if !ok {
			writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "runtime_release_inspection_unsupported"})
			return
		}
		var request struct {
			Version   string `json:"version"`
			Reference string `json:"reference"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		select {
		case runtimeReleaseInProgress <- struct{}{}:
			defer func() { <-runtimeReleaseInProgress }()
		default:
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "runtime_release_inspection_busy"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
		defer cancel()
		manifest, err := inspector.InspectRuntimeRelease(ctx, request.Reference, request.Version)
		if errors.Is(err, sites.ErrInvalid) {
			http.Error(w, "Invalid runtime release", http.StatusBadRequest)
			return
		}
		if err != nil {
			slog.Error("runtime release inspection failed", "error", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "runtime_release_inspection_failed"})
			return
		}
		writeJSON(w, http.StatusOK, manifest)
	}))
	mux.HandleFunc("POST /v1/worker/runtime-releases/resolve", authorized(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		resolver, ok := service.(runtimeReleaseResolver)
		if !ok {
			writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "runtime_release_resolution_unsupported"})
			return
		}
		var request struct {
			Version string `json:"version"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		select {
		case runtimeReleaseInProgress <- struct{}{}:
			defer func() { <-runtimeReleaseInProgress }()
		default:
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "runtime_release_inspection_busy"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
		defer cancel()
		candidate, err := resolver.ResolveRuntimeRelease(ctx, request.Version)
		if errors.Is(err, sites.ErrInvalid) {
			http.Error(w, "Invalid runtime release", http.StatusBadRequest)
			return
		}
		if err != nil {
			slog.Error("runtime release resolution failed", "error", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "runtime_release_resolution_failed"})
			return
		}
		writeJSON(w, http.StatusOK, candidate)
	}))
	mux.HandleFunc("GET /v1/worker/runtime-default", authorized(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		runtime, ok := service.(runtimeDefaultService)
		if !ok {
			writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "runtime_default_unsupported"})
			return
		}
		snapshot, err := runtime.DefaultRuntimeRelease()
		if err != nil {
			slog.Error("default runtime inspection failed", "error", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "runtime_default_unavailable"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"release": snapshot})
	}))
	mux.HandleFunc("PUT /v1/worker/runtime-default", authorized(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		runtime, ok := service.(runtimeDefaultService)
		if !ok {
			writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "runtime_default_unsupported"})
			return
		}
		var request struct {
			Version   string `json:"version"`
			Reference string `json:"reference"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		select {
		case runtimeReleaseInProgress <- struct{}{}:
			defer func() { <-runtimeReleaseInProgress }()
		default:
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "runtime_release_inspection_busy"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
		defer cancel()
		snapshot, err := runtime.SetDefaultRuntimeRelease(ctx, request.Reference, request.Version)
		if errors.Is(err, sites.ErrInvalid) {
			http.Error(w, "Invalid runtime release", http.StatusBadRequest)
			return
		}
		if err != nil {
			slog.Error("default runtime selection failed", "error", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "runtime_default_selection_failed"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"release": snapshot})
	}))
	mux.HandleFunc("POST /v1/worker/updates", authorized(func(w http.ResponseWriter, r *http.Request) {
		if updater == nil {
			http.Error(w, "Updates from the portal require a managed worker installation. Development workers running directly from source are updated from their source checkout.", http.StatusServiceUnavailable)
			return
		}
		if supported, reason := updater.UpdateSupport(); !supported {
			if reason == "" {
				reason = ErrUpdatesUnavailable.Error()
			}
			http.Error(w, reason, http.StatusServiceUnavailable)
			return
		}
		var request struct {
			Version string `json:"version"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		if !gate.BlockForUpdate() {
			http.Error(w, "Worker has active mutations or an update already in progress", http.StatusConflict)
			return
		}
		if busy, ok := service.(UpdateBusyService); ok {
			active, err := busy.UpdateBusy()
			if err != nil {
				gate.Unblock()
				http.Error(w, "Unable to verify worker activity", http.StatusServiceUnavailable)
				return
			}
			if active {
				gate.Unblock()
				http.Error(w, "Worker has active site or synchronization activity", http.StatusConflict)
				return
			}
		}
		if err := updater.RequestUpdate(request.Version); err != nil {
			gate.Unblock()
			switch {
			case errors.Is(err, ErrUpdatesUnavailable):
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
			case errors.Is(err, ErrUpdateBusy):
				http.Error(w, err.Error(), http.StatusConflict)
			case errors.Is(err, ErrInvalidUpdate):
				http.Error(w, err.Error(), http.StatusBadRequest)
			default:
				http.Error(w, "Unable to accept worker update", http.StatusServiceUnavailable)
			}
			return
		}
		gate.UpdateAccepted()
		writeJSON(w, http.StatusAccepted, map[string]string{"state": "accepted", "version": request.Version})
	}))
	mux.HandleFunc("POST /v1/sites", authorized(func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			http.Error(w, "Site service unavailable", http.StatusServiceUnavailable)
			return
		}
		var request sites.Request
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		site, err := service.Create(request)
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, site)
	}))
	mux.HandleFunc("PUT /v1/sites/{slug}/resources", authorized(func(w http.ResponseWriter, r *http.Request) {
		resources, ok := service.(resourceService)
		if !ok {
			http.Error(w, "Resource service unavailable", http.StatusServiceUnavailable)
			return
		}
		var allocation sites.ResourceAllocation
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&allocation) != nil || decoder.Decode(&struct{}{}) != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		site, err := resources.UpdateResources(r.PathValue("slug"), allocation)
		if err != nil {
			resourceAdmissionError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, site)
	}))
	mux.HandleFunc("PUT /v1/sites/{slug}/analytics", authorized(func(w http.ResponseWriter, r *http.Request) {
		analytics, ok := service.(analyticsService)
		if !ok {
			http.Error(w, "Analytics service unavailable", http.StatusServiceUnavailable)
			return
		}
		var request sites.Analytics
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		site, err := analytics.UpdateAnalytics(r.PathValue("slug"), request)
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, site)
	}))
	mux.HandleFunc("PUT /v1/sites/{slug}/hosting-size", authorized(func(w http.ResponseWriter, r *http.Request) {
		resources, ok := service.(hostingSizeService)
		if !ok {
			http.Error(w, "Hosting size service unavailable", http.StatusServiceUnavailable)
			return
		}
		var request struct {
			SizeID    string                   `json:"size_id"`
			Resources sites.ResourceAllocation `json:"resources"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		site, err := resources.UpdateHostingSize(r.PathValue("slug"), request.SizeID, request.Resources)
		if err != nil {
			resourceAdmissionError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, site)
	}))
	mux.HandleFunc("GET /v1/sites", authorized(func(w http.ResponseWriter, _ *http.Request) {
		if service == nil {
			http.Error(w, "Site service unavailable", http.StatusServiceUnavailable)
			return
		}
		result, err := service.List()
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}))
	mux.HandleFunc("GET /v1/sites/{slug}", authorized(func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			http.Error(w, "Site service unavailable", http.StatusServiceUnavailable)
			return
		}
		result, err := service.Get(r.PathValue("slug"))
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}))
	mux.HandleFunc("GET /v1/sites/{slug}/ssh", authorized(func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			http.Error(w, "Site service unavailable", http.StatusServiceUnavailable)
			return
		}
		result, err := service.SSHStatus(r.PathValue("slug"))
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}))
	mux.HandleFunc("PUT /v1/sites/{slug}/ssh", authorized(func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			http.Error(w, "Site service unavailable", http.StatusServiceUnavailable)
			return
		}
		var request sites.SSHRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 270<<10))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		result, err := service.ConfigureSSH(r.PathValue("slug"), request)
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}))
	mux.HandleFunc("DELETE /v1/sites/{slug}/ssh", authorized(func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			http.Error(w, "Site service unavailable", http.StatusServiceUnavailable)
			return
		}
		result, err := service.DisableSSH(r.PathValue("slug"))
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}))
	mux.HandleFunc("POST /v1/sites/{slug}/backups", authorized(func(w http.ResponseWriter, r *http.Request) {
		backups, ok := service.(backupService)
		if !ok {
			http.Error(w, "Backup service unavailable", http.StatusServiceUnavailable)
			return
		}
		var request struct {
			OperationID string `json:"operation_id"`
			KeepStopped bool   `json:"keep_stopped"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		var status sites.BackupStatus
		var err error
		if options, ok := service.(backupOptionsService); ok {
			status, err = options.StartBackupWithOptions(r.PathValue("slug"), request.OperationID, request.KeepStopped)
		} else if request.KeepStopped {
			http.Error(w, "Migration backup unavailable", http.StatusServiceUnavailable)
			return
		} else {
			status, err = backups.StartBackup(r.PathValue("slug"), request.OperationID)
		}
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, status)
	}))
	mux.HandleFunc("POST /v1/sites/{slug}/runtime-upgrades", authorized(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		runtime, ok := service.(runtimeUpgradeService)
		if !ok || !runtime.RuntimeUpgradeSupported() {
			http.Error(w, "Runtime upgrade service unavailable", http.StatusNotImplemented)
			return
		}
		var request struct {
			OperationID string `json:"operation_id"`
			Reference   string `json:"reference"`
			Version     string `json:"version"`
			Confirmed   bool   `json:"confirmed"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF || !request.Confirmed {
			http.Error(w, "Invalid or unconfirmed runtime upgrade", http.StatusBadRequest)
			return
		}
		select {
		case runtimeReleaseInProgress <- struct{}{}:
			defer func() { <-runtimeReleaseInProgress }()
		default:
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "runtime_release_inspection_busy"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
		defer cancel()
		status, err := runtime.StartRuntimeUpgrade(ctx, r.PathValue("slug"), request.OperationID, request.Reference, request.Version)
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, status)
	}))
	mux.HandleFunc("GET /v1/sites/{slug}/runtime-upgrades/{operation}", authorized(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		runtime, ok := service.(runtimeUpgradeService)
		if !ok || !runtime.RuntimeUpgradeSupported() {
			http.Error(w, "Runtime upgrade service unavailable", http.StatusNotImplemented)
			return
		}
		status, err := runtime.RuntimeUpgrade(r.PathValue("slug"), r.PathValue("operation"))
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, status)
	}))
	mux.HandleFunc("POST /v1/sites/{slug}/runtime-upgrades/{operation}/recovery", authorized(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		runtime, ok := service.(runtimeUpgradeService)
		if !ok || !runtime.RuntimeUpgradeSupported() {
			http.Error(w, "Runtime upgrade service unavailable", http.StatusNotImplemented)
			return
		}
		var request struct {
			RecoveryID string `json:"recovery_id"`
			Confirmed  bool   `json:"confirmed"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF || !request.Confirmed {
			http.Error(w, "Invalid or unconfirmed runtime recovery", http.StatusBadRequest)
			return
		}
		status, err := runtime.RecoverRuntimeUpgrade(r.PathValue("slug"), r.PathValue("operation"), request.RecoveryID, request.Confirmed)
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, status)
	}))
	mux.HandleFunc("PUT /v1/restores/{operation}/bundle", authorized(func(w http.ResponseWriter, r *http.Request) {
		restores, ok := service.(restoreService)
		if !ok {
			http.Error(w, "Restore service unavailable", http.StatusServiceUnavailable)
			return
		}
		size, err := strconv.ParseInt(r.Header.Get("X-Backup-Size"), 10, 64)
		if err != nil || size <= 0 || size > sites.MaxRestoreBundleSize {
			http.Error(w, "Invalid backup size", http.StatusBadRequest)
			return
		}
		receipt, err := restores.UploadRestore(r.PathValue("operation"), size, r.Header.Get("X-Backup-SHA256"), r.Body)
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, receipt)
	}))
	mux.HandleFunc("DELETE /v1/restores/{operation}/bundle", authorized(func(w http.ResponseWriter, r *http.Request) {
		restores, ok := service.(restoreService)
		if !ok {
			http.Error(w, "Restore service unavailable", http.StatusServiceUnavailable)
			return
		}
		if err := restores.DeleteRestoreBundle(r.PathValue("operation")); err != nil {
			siteError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST /v1/sites/{slug}/restores", authorized(func(w http.ResponseWriter, r *http.Request) {
		restores, ok := service.(restoreService)
		if !ok {
			http.Error(w, "Restore service unavailable", http.StatusServiceUnavailable)
			return
		}
		var request sites.RestoreRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		status, err := restores.StartRestore(r.PathValue("slug"), request)
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, status)
	}))
	mux.HandleFunc("POST /v1/sites/{slug}/demo-restores", authorized(func(w http.ResponseWriter, r *http.Request) {
		demo, ok := service.(demoRestoreService)
		if !ok || !demo.DemoRestoreSupported() {
			http.Error(w, "Demo restore service unavailable", http.StatusServiceUnavailable)
			return
		}
		var request sites.DemoRestoreRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 48<<10))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		status, err := demo.StartDemoRestore(r.PathValue("slug"), request)
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, status)
	}))
	mux.HandleFunc("GET /v1/sites/{slug}/restores/{operation}", authorized(func(w http.ResponseWriter, r *http.Request) {
		restores, ok := service.(restoreService)
		if !ok {
			http.Error(w, "Restore service unavailable", http.StatusServiceUnavailable)
			return
		}
		status, err := restores.RestoreStatus(r.PathValue("slug"), r.PathValue("operation"))
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, status)
	}))
	mux.HandleFunc("GET /v1/sites/{slug}/backups/{operation}", authorized(func(w http.ResponseWriter, r *http.Request) {
		backups, ok := service.(backupService)
		if !ok {
			http.Error(w, "Backup service unavailable", http.StatusServiceUnavailable)
			return
		}
		status, err := backups.BackupStatus(r.PathValue("slug"), r.PathValue("operation"))
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, status)
	}))
	mux.HandleFunc("GET /v1/sites/{slug}/backups/{operation}/bundle", authorized(func(w http.ResponseWriter, r *http.Request) {
		backups, ok := service.(backupService)
		if !ok {
			http.Error(w, "Backup service unavailable", http.StatusServiceUnavailable)
			return
		}
		file, status, err := backups.OpenBackup(r.PathValue("slug"), r.PathValue("operation"))
		if err != nil {
			siteError(w, err)
			return
		}
		defer file.Close()
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Content-Length", strconv.FormatInt(status.Size, 10))
		w.Header().Set("Cache-Control", "no-store")
		if _, err := io.Copy(w, file); err != nil {
			slog.Error("Backup transfer interrupted", "operation", status.OperationID, "error", err)
		}
	}))
	mux.HandleFunc("DELETE /v1/sites/{slug}/backups/{operation}", authorized(func(w http.ResponseWriter, r *http.Request) {
		backups, ok := service.(backupService)
		if !ok {
			http.Error(w, "Backup service unavailable", http.StatusServiceUnavailable)
			return
		}
		if err := backups.DeleteBackup(r.PathValue("slug"), r.PathValue("operation")); err != nil {
			siteError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("GET /v1/sites/{slug}/environment-tables", authorized(func(w http.ResponseWriter, r *http.Request) {
		tables, ok := service.(environmentTableService)
		if !ok {
			http.Error(w, "Native environment synchronization is unavailable", http.StatusServiceUnavailable)
			return
		}
		result, err := tables.EnvironmentTables(r.PathValue("slug"), r.URL.Query().Get("environment"))
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string][]string{"tables": result})
	}))
	mux.HandleFunc("GET /v1/sites/{slug}/tables", authorized(func(w http.ResponseWriter, r *http.Request) {
		tables, ok := service.(environmentTableService)
		if !ok {
			http.Error(w, "Native environment synchronization is unavailable", http.StatusServiceUnavailable)
			return
		}
		result, err := tables.SiteTables(r.PathValue("slug"))
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string][]string{"tables": result})
	}))
	mux.HandleFunc("POST /v1/sites/{slug}/environment-sync", authorized(func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			http.Error(w, "Site service unavailable", http.StatusServiceUnavailable)
			return
		}
		var request sites.EnvironmentSyncRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		result, err := service.StartEnvironmentSync(r.PathValue("slug"), request)
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, result)
	}))
	mux.HandleFunc("GET /v1/sites/{slug}/environment-sync/{operation}", authorized(func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			http.Error(w, "Site service unavailable", http.StatusServiceUnavailable)
			return
		}
		result, err := service.EnvironmentSyncStatus(r.PathValue("slug"), r.PathValue("operation"))
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}))
	mux.HandleFunc("POST /v1/sites/{slug}/environment-sync/{operation}/cancel", authorized(func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			http.Error(w, "Site service unavailable", http.StatusServiceUnavailable)
			return
		}
		var request sites.EnvironmentSyncCancelRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		result, err := service.CancelEnvironmentSync(r.PathValue("slug"), r.PathValue("operation"), request)
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}))
	mux.HandleFunc("POST /v1/sites/{slug}/environment-sync/{operation}/restore", authorized(func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			http.Error(w, "Site service unavailable", http.StatusServiceUnavailable)
			return
		}
		// This endpoint accepts no commands, identity, or other request fields.
		var request struct{}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != io.EOF {
			if err != nil || decoder.Decode(&struct{}{}) != io.EOF {
				http.Error(w, "Invalid JSON request", http.StatusBadRequest)
				return
			}
		}
		result, err := service.RestoreEnvironmentSync(r.PathValue("slug"), r.PathValue("operation"))
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}))
	mux.HandleFunc("DELETE /v1/sites/{slug}/ingress", authorized(func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			http.Error(w, "Site service unavailable", http.StatusServiceUnavailable)
			return
		}
		var request struct {
			Hostname         string `json:"hostname"`
			ConfirmedRemoved bool   `json:"confirmed_removed"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		if err := service.ReleaseManagedIngress(r.PathValue("slug"), request.Hostname, request.ConfirmedRemoved); err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "released"})
	}))
	mux.HandleFunc("POST /v1/sites/{slug}/address", authorized(func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			http.Error(w, "Site service unavailable", http.StatusServiceUnavailable)
			return
		}
		var request struct {
			ExpectedURL string `json:"expected_url"`
			PublicURL   string `json:"public_url"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		result, err := service.UpdateAddress(r.PathValue("slug"), request.ExpectedURL, request.PublicURL)
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}))
	mux.HandleFunc("POST /v1/sites/{slug}/abort", authorized(func(w http.ResponseWriter, r *http.Request) {
		emergency, ok := service.(emergencySiteService)
		if !ok {
			http.Error(w, "Emergency stop is unavailable on this worker", http.StatusNotImplemented)
			return
		}
		var request struct {
			Confirmation string `json:"confirmation"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF || request.Confirmation != r.PathValue("slug") {
			http.Error(w, "Exact site slug confirmation is required", http.StatusBadRequest)
			return
		}
		if err := emergency.EmergencyStop(r.PathValue("slug"), request.Confirmation); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"stopped": true, "inspection_required": true})
	}))
	mux.HandleFunc("GET /v1/sites/{slug}/abort", authorized(func(w http.ResponseWriter, r *http.Request) {
		emergency, ok := service.(emergencyInspectionService)
		if !ok {
			http.Error(w, "Emergency inspection is unavailable on this worker", http.StatusNotImplemented)
			return
		}
		proof, err := emergency.InspectEmergency(r.PathValue("slug"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		writeJSON(w, http.StatusOK, proof)
	}))
	mux.HandleFunc("POST /v1/sites/{slug}/abort/release", authorized(func(w http.ResponseWriter, r *http.Request) {
		emergency, ok := service.(emergencyInspectionService)
		if !ok {
			http.Error(w, "Emergency release is unavailable on this worker", http.StatusNotImplemented)
			return
		}
		var request struct {
			Confirmation          string               `json:"confirmation"`
			Inspected             bool                 `json:"inspected"`
			Proof                 sites.EmergencyProof `json:"proof"`
			CancelRuntimeUpgrades []string             `json:"cancel_runtime_upgrades"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF ||
			request.Confirmation != r.PathValue("slug") || !request.Inspected {
			http.Error(w, "Exact slug and inspection confirmation are required", http.StatusBadRequest)
			return
		}
		var releaseErr error
		if len(request.CancelRuntimeUpgrades) != 0 {
			cancellation, ok := service.(runtimeCancellationService)
			if !ok {
				http.Error(w, "Update the worker to safely cancel an unaccepted runtime operation", http.StatusNotImplemented)
				return
			}
			releaseErr = cancellation.ReleaseEmergencyWithRuntimeCancellations(r.PathValue("slug"), request.Proof, request.CancelRuntimeUpgrades)
		} else {
			releaseErr = emergency.ReleaseEmergency(r.PathValue("slug"), request.Proof)
		}
		if err := releaseErr; err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"released": true})
	}))
	mux.HandleFunc("POST /v1/sites/{slug}/{action}", authorized(func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			http.Error(w, "Site service unavailable", http.StatusServiceUnavailable)
			return
		}
		result, err := service.Operate(r.PathValue("slug"), r.PathValue("action"))
		if err != nil {
			if r.PathValue("action") == "start" {
				resourceAdmissionError(w, err)
			} else {
				siteError(w, err)
			}
			return
		}
		writeJSON(w, http.StatusOK, result)
	}))
	mux.HandleFunc("POST /v1/sites/{slug}/refresh-wordpress", authorized(func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			http.Error(w, "Site service unavailable", http.StatusServiceUnavailable)
			return
		}
		result, err := service.RefreshWordPressInformation(r.PathValue("slug"))
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}))
	mux.HandleFunc("POST /v1/sites/{slug}/wordpress-administrators", authorized(func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			http.Error(w, "Site service unavailable", http.StatusServiceUnavailable)
			return
		}
		var request sites.WordPressAdministratorRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		if err := service.CreateWordPressAdministrator(r.PathValue("slug"), request); err != nil {
			if errors.Is(err, sites.ErrWordPressUserExists) {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "wordpress_user_exists"})
			} else {
				siteError(w, err)
			}
			return
		}
		writeJSON(w, http.StatusCreated, map[string]string{"status": "created"})
	}))
	mux.HandleFunc("DELETE /v1/sites/{slug}", authorized(func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			http.Error(w, "Site service unavailable", http.StatusServiceUnavailable)
			return
		}
		var request struct {
			Confirmation string `json:"confirmation"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		if err := service.Purge(r.PathValue("slug"), request.Confirmation); err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
	}))
	registerResourceHoldRoutes(mux, authorized, service)
	return &gateAwareHandler{Handler: mux, gate: gate}
}

func resourceAdmissionError(w http.ResponseWriter, err error) {
	if err == sites.ErrInsufficientResources {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "insufficient_resources"})
		return
	}
	siteError(w, err)
}

func siteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, sites.ErrAddressPartial):
		slog.Error("site address update may be partial", "error", err)
		http.Error(w, sites.ErrAddressPartial.Error()+"; inspect the worker site and address log", http.StatusInternalServerError)
	case errors.Is(err, sites.ErrInvalid):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, sites.ErrExists), errors.Is(err, sites.ErrConflict):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, sites.ErrNotFound):
		http.Error(w, "Site not found", http.StatusNotFound)
	default:
		slog.Error("site API failed", "error", err)
		http.Error(w, "Site operation failed; check the worker logs.", http.StatusInternalServerError)
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		slog.Error("failed to write API response", "error", err)
	}
}
