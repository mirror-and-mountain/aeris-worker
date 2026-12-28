package sites

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mirror-and-mountain/aeris-worker/internal/apps"
)

type DistributedSyncExportStatus struct {
	OperationID     string  `json:"operation_id"`
	State           string  `json:"state"`
	Phase           string  `json:"phase"`
	Size            int64   `json:"size"`
	SHA256          string  `json:"sha256,omitempty"`
	Error           *string `json:"error"`
	CancelRequested bool    `json:"cancel_requested"`
	Resolved        bool    `json:"resolved"`
}

func distributedExportStatus(op portalSyncOperation) DistributedSyncExportStatus {
	return DistributedSyncExportStatus{OperationID: op.OperationID, State: op.State, Phase: op.Phase,
		Size: op.BundleSize, SHA256: op.BundleSHA256, Error: op.Error, CancelRequested: op.CancelRequested, Resolved: op.Resolved}
}

func matchesDistributedFence(op portalSyncOperation, root string, req DistributedSyncFenceRequest) bool {
	return op.Mode == "distributed" && op.Role == req.Role && op.Root == root &&
		op.Source == req.Source && op.Destination == req.Destination &&
		op.SourceSlug == req.SourceSlug && op.DestinationSlug == req.DestinationSlug &&
		reflect.DeepEqual(op.Selection, req.Selection)
}

func (m *Manager) distributedSyncRequest(slug, id, role string) (DistributedSyncFenceRequest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return DistributedSyncFenceRequest{}, err
	}
	op, err := m.readSyncOperation(id)
	if err != nil {
		return DistributedSyncFenceRequest{}, err
	}
	req := DistributedSyncFenceRequest{OperationID: op.OperationID, Role: op.Role, Source: op.Source, Destination: op.Destination,
		SourceSlug: op.SourceSlug, DestinationSlug: op.DestinationSlug, Selection: op.Selection}
	if op.Root != groupRoot(rec) || op.Mode != "distributed" || op.Role != role || validateDistributedFence(slug, req) != nil {
		return DistributedSyncFenceRequest{}, ErrConflict
	}
	return req, nil
}

// OpenDistributedSyncBundleByID opens the original source bundle using its durable selection.
func (m *Manager) OpenDistributedSyncBundleByID(slug, id string) (io.ReadCloser, DistributedSyncExportStatus, error) {
	req, err := m.distributedSyncRequest(slug, id, "source")
	if err != nil {
		return nil, DistributedSyncExportStatus{}, err
	}
	return m.OpenDistributedSyncBundle(slug, req)
}

// DistributedSyncStatus inspects an operation without starting or repeating data work.
func (m *Manager) DistributedSyncStatus(slug string, req DistributedSyncFenceRequest) (DistributedSyncExportStatus, error) {
	if err := validateDistributedFence(slug, req); err != nil {
		return DistributedSyncExportStatus{}, err
	}
	req.OperationID = strings.ToLower(req.OperationID)
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return DistributedSyncExportStatus{}, err
	}
	root := groupRoot(rec)
	op, err := m.readSyncOperation(req.OperationID)
	if err != nil {
		return DistributedSyncExportStatus{}, err
	}
	if !matchesDistributedFence(op, root, req) {
		return DistributedSyncExportStatus{}, ErrConflict
	}
	run := m.syncRuns[root]
	if (!op.Resolved && (run == nil || run.op.OperationID != op.OperationID || (run.op.State == "failed" && op.State != "failed"))) ||
		(op.Resolved && run != nil && run.op.OperationID == op.OperationID) {
		return DistributedSyncExportStatus{}, fmt.Errorf("%w: synchronization outcome is not confirmed", ErrConflict)
	}
	return distributedExportStatus(op), nil
}

// ExportDistributedSync starts or inspects the original fenced source export.
func (m *Manager) ExportDistributedSync(slug string, req DistributedSyncFenceRequest) (DistributedSyncExportStatus, error) {
	return m.exportDistributedBundle(slug, req, false)
}

// ExportThemeSeed stages a fresh-install theme using the existing source fence.
func (m *Manager) ExportThemeSeed(slug string, req DistributedSyncFenceRequest) (DistributedSyncExportStatus, error) {
	if !reflect.DeepEqual(normalizeDistributedSelection(req.Selection), EnvironmentSyncSelection{Theme: true}) {
		return DistributedSyncExportStatus{}, ErrInvalid
	}
	return m.exportDistributedBundle(slug, req, true)
}

func (m *Manager) exportDistributedBundle(slug string, req DistributedSyncFenceRequest, seed bool) (DistributedSyncExportStatus, error) {
	if err := validateDistributedFence(slug, req); err != nil || req.Role != "source" {
		return DistributedSyncExportStatus{}, ErrInvalid
	}
	req.OperationID = strings.ToLower(req.OperationID)
	operation, err := m.emergency.begin(m.ctx, slug)
	if err != nil {
		return DistributedSyncExportStatus{}, err
	}
	transferred := false
	defer func() {
		if !transferred {
			m.emergency.finish(operation)
		}
	}()
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := operation.ctx.Err(); err != nil {
		return DistributedSyncExportStatus{}, err
	}
	source, err := m.lifecycleRecord(slug)
	if err != nil {
		return DistributedSyncExportStatus{}, err
	}
	capability := apps.PortalSync
	if seed {
		capability = apps.ThemeSeed
	}
	if err := requireCapability(source.Application, capability); err != nil {
		return DistributedSyncExportStatus{}, err
	}
	root := groupRoot(source)
	if err := m.emergency.attach(operation, root); err != nil {
		return DistributedSyncExportStatus{}, err
	}
	op, err := m.readSyncOperation(req.OperationID)
	if err != nil {
		return DistributedSyncExportStatus{}, err
	}
	if !matchesDistributedFence(op, root, req) {
		return DistributedSyncExportStatus{}, ErrConflict
	}
	if op.Phase != "fenced" && op.ThemeSeed != seed {
		return DistributedSyncExportStatus{}, fmt.Errorf("%w: export mode does not match the original operation", ErrConflict)
	}
	if run := m.syncRuns[root]; op.Resolved && run != nil && run.op.OperationID == op.OperationID {
		return DistributedSyncExportStatus{}, fmt.Errorf("%w: synchronization release is not confirmed", ErrConflict)
	}
	if run := m.syncRuns[root]; !op.Resolved && (run == nil || run.op.OperationID != op.OperationID || run.op.State == "failed" && op.State != "failed") {
		return DistributedSyncExportStatus{}, fmt.Errorf("%w: synchronization outcome is not confirmed", ErrConflict)
	}
	if !op.Resolved && (op.CancelRequested || m.syncRuns[root].op.CancelRequested) {
		return DistributedSyncExportStatus{}, fmt.Errorf("%w: synchronization was canceled", ErrConflict)
	}
	if op.Resolved || op.State == "failed" || op.Phase == "exported" || op.Phase == "exporting" {
		return distributedExportStatus(op), nil
	}
	run := m.syncRuns[root]
	if op.State != "running" || op.Phase != "fenced" || run == nil || run.op.OperationID != op.OperationID || run.cancel != nil {
		return DistributedSyncExportStatus{}, ErrConflict
	}
	op.Phase, op.ThemeSeed = "exporting", seed
	run.op = op
	if err := m.writeSyncOperation(op); err != nil {
		run.op.State = "failed"
		return DistributedSyncExportStatus{}, err
	}
	ctx, cancel := context.WithTimeout(operation.ctx, 30*time.Minute)
	run.cancel = cancel
	m.jobs.Add(1)
	transferred = true
	go func() {
		defer m.jobs.Done()
		defer m.emergency.finish(operation)
		defer cancel()
		size, digest, exportErr := m.writeDistributedSyncBundle(ctx, source, op.Selection, op.OperationID, seed)
		m.mu.Lock()
		defer m.mu.Unlock()
		exportErr = errors.Join(exportErr, ctx.Err())
		if exportErr != nil {
			slog.Error("distributed synchronization export failed", "operation_id", run.op.OperationID, "error", exportErr)
			message := "Selective synchronization export failed or was interrupted. Inspect the worker before releasing the fence."
			run.op.State, run.op.Error, run.op.Phase = "failed", &message, "failed"
		} else {
			run.op.BundleSize, run.op.BundleSHA256, run.op.Phase = size, digest, "exported"
		}
		if err := m.writeSyncOperation(run.op); err != nil {
			run.op.State = "failed"
			slog.Error("failed to persist distributed synchronization export", "operation_id", run.op.OperationID, "error", err)
		}
		run.cancel = nil
	}()
	return distributedExportStatus(op), nil
}

type distributedSyncReader struct {
	file *os.File
	m    *Manager
	run  *portalSyncRun
	once sync.Once
	err  error
}

func (r *distributedSyncReader) Read(p []byte) (int, error) {
	return r.file.Read(p)
}

func (r *distributedSyncReader) Close() error {
	r.once.Do(func() {
		r.err = r.file.Close()
		r.m.mu.Lock()
		defer r.m.mu.Unlock()
		r.run.transfers--
	})
	return r.err
}

// OpenDistributedSyncBundle streams only the completed export for its still-fenced operation.
func (m *Manager) OpenDistributedSyncBundle(slug string, req DistributedSyncFenceRequest) (io.ReadCloser, DistributedSyncExportStatus, error) {
	if err := validateDistributedFence(slug, req); err != nil || req.Role != "source" {
		return nil, DistributedSyncExportStatus{}, ErrInvalid
	}
	req.OperationID = strings.ToLower(req.OperationID)
	m.mu.Lock()
	defer m.mu.Unlock()
	source, err := m.lifecycleRecord(slug)
	if err != nil {
		return nil, DistributedSyncExportStatus{}, err
	}
	op, err := m.readSyncOperation(req.OperationID)
	if err != nil {
		return nil, DistributedSyncExportStatus{}, err
	}
	run := m.syncRuns[groupRoot(source)]
	if !matchesDistributedFence(op, groupRoot(source), req) || op.Resolved || op.CancelRequested || op.State != "running" || op.Phase != "exported" ||
		run == nil || run.op.OperationID != op.OperationID || run.op.State != "running" ||
		run.op.CancelRequested ||
		!validRestoreReceipt(op.OperationID, op.BundleSize, op.BundleSHA256) {
		return nil, DistributedSyncExportStatus{}, ErrConflict
	}
	fd, err := unix.Open(m.syncOperationPath(op.OperationID, ".bundle"), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, DistributedSyncExportStatus{}, err
	}
	file := os.NewFile(uintptr(fd), op.OperationID)
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != op.BundleSize {
		return nil, DistributedSyncExportStatus{}, errors.Join(fmt.Errorf("invalid private selective sync bundle"), err, file.Close())
	}
	run.transfers++
	return &distributedSyncReader{file: file, m: m, run: run}, distributedExportStatus(op), nil
}
