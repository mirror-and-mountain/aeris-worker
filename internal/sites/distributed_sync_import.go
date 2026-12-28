package sites

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mirror-and-mountain/aeris-worker/internal/apps"
)

// UploadDistributedSyncBundleByID receives a bundle for the original destination selection.
func (m *Manager) UploadDistributedSyncBundleByID(slug, id string, size int64, digest string, body io.Reader) (DistributedSyncExportStatus, error) {
	req, err := m.distributedSyncRequest(slug, id, "destination")
	if err != nil {
		return DistributedSyncExportStatus{}, err
	}
	return m.UploadDistributedSyncBundle(slug, req, size, digest, body)
}

// StartDistributedSyncImport starts or inspects the original fenced destination operation.
func (m *Manager) StartDistributedSyncImport(slug string, req DistributedSyncFenceRequest) (DistributedSyncExportStatus, error) {
	if err := validateDistributedFence(slug, req); err != nil || req.Role != "destination" {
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
	destination, err := m.lifecycleRecord(slug)
	if err != nil {
		return DistributedSyncExportStatus{}, err
	}
	if err := requireCapability(destination.Application, apps.PortalSync); err != nil {
		return DistributedSyncExportStatus{}, err
	}
	root := groupRoot(destination)
	if err := m.emergency.attach(operation, root); err != nil {
		return DistributedSyncExportStatus{}, err
	}
	op, err := m.readSyncOperation(req.OperationID)
	if err != nil {
		return DistributedSyncExportStatus{}, err
	}
	run := m.syncRuns[root]
	if !matchesDistributedFence(op, root, req) ||
		(!op.Resolved && (run == nil || run.op.OperationID != op.OperationID || (run.op.State == "failed" && op.State != "failed"))) ||
		(op.Resolved && run != nil && run.op.OperationID == op.OperationID) {
		return DistributedSyncExportStatus{}, ErrConflict
	}
	if op.Resolved || op.State == "failed" || op.State == "succeeded" || run.cancel != nil {
		return distributedExportStatus(op), nil
	}
	if op.State != "running" || op.Phase != "received" || op.CancelRequested || run.op.CancelRequested || run.cancel != nil || run.transfers != 0 {
		return DistributedSyncExportStatus{}, ErrConflict
	}
	if op.SafetyBackupID == "" {
		return DistributedSyncExportStatus{}, fmt.Errorf("%w: destination safety backup is required", ErrConflict)
	}
	safety, err := m.readBackup(slug, op.SafetyBackupID)
	if err != nil {
		return DistributedSyncExportStatus{}, err
	}
	if safety.State != "succeeded" || !validRestoreReceipt(safety.OperationID, safety.Size, safety.SHA256) || destination.Status != "ready" {
		return DistributedSyncExportStatus{}, fmt.Errorf("%w: destination safety backup is not confirmed", ErrConflict)
	}
	op.Phase = "importing"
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
		err := m.applyDistributedSync(ctx, run, destination)
		m.mu.Lock()
		defer m.mu.Unlock()
		err = errors.Join(err, ctx.Err())
		if run.op.CancelRequested && err == nil {
			err = context.Canceled
		}
		if err == nil {
			current, readErr := m.lifecycleRecord(destination.Slug)
			if readErr != nil {
				err = readErr
			} else {
				current.Status, current.Operation, current.Error = "ready", "", ""
				err = m.writeRecord(current)
			}
		}
		if err != nil {
			slog.Error("distributed synchronization import failed", "operation_id", run.op.OperationID, "error", err)
			message := "Selective synchronization failed or was interrupted. Inspect the destination and its safety backup."
			run.op.State, run.op.Error, run.op.Phase = "failed", &message, "failed"
			if run.op.Mutated {
				current, readErr := m.lifecycleRecord(destination.Slug)
				if readErr == nil {
					stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Minute)
					stopErr := m.runLifecycleContext(stopCtx, current, runtimeServices(current, "stop"))
					stopCancel()
					current.Status, current.Operation, current.Error = "failed", "environment-sync", message
					readErr = errors.Join(stopErr, m.writeRecord(current))
				}
				if readErr != nil {
					run.op.Error = stringPointer("Synchronization outcome is uncertain; inspect the worker and destination before recovery.")
					slog.Error("failed to fence interrupted synchronization destination", "operation_id", run.op.OperationID, "error", readErr)
				}
			}
		} else {
			run.op.State, run.op.Error, run.op.Phase = "succeeded", nil, "complete"
		}
		if err := m.writeSyncOperation(run.op); err != nil {
			run.op.State = "failed"
			slog.Error("failed to persist distributed synchronization outcome", "operation_id", run.op.OperationID, "error", err)
		}
		run.cancel = nil
	}()
	return distributedExportStatus(op), nil
}

func (m *Manager) applyDistributedSync(ctx context.Context, run *portalSyncRun, destination record) (result error) {
	fd, err := unix.Open(m.syncOperationPath(run.op.OperationID, ".bundle"), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), run.op.OperationID)
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != run.op.BundleSize ||
		!validRestoreReceipt(run.op.OperationID, run.op.BundleSize, run.op.BundleSHA256) {
		return errors.Join(errors.New("invalid private selective sync bundle"), err)
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, &contextReader{ctx: ctx, reader: file}); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != run.op.BundleSHA256 {
		return errors.New("selective sync bundle checksum mismatch")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	work := m.syncOperationPath(run.op.OperationID, ".import-work")
	defer func() { result = errors.Join(result, os.RemoveAll(work)) }()
	theme := destination.ThemeSlug
	if theme == "" {
		theme = destination.Slug
	}
	manifest, err := extractDistributedSyncBundle(ctx, file, work, RestoreExternalSource{
		SiteSlug: run.op.SourceSlug, Environment: run.op.Source,
	}, destination.Application, theme, run.op.Selection)
	if err != nil {
		return err
	}
	selection := run.op.Selection
	if selection.Database || len(selection.Tables) != 0 {
		prefix, err := m.siteTablePrefix(ctx, destination)
		if err != nil {
			return err
		}
		if prefix != manifest.TablePrefix {
			return fmt.Errorf("%w: source and destination WordPress table prefixes differ", ErrConflict)
		}
		for _, table := range selection.Tables {
			if !strings.HasPrefix(table, prefix) {
				return fmt.Errorf("%w: selected table must use the WordPress table prefix", ErrInvalid)
			}
		}
	}
	if err := m.syncPhase(ctx, run, "pausing destination"); err != nil {
		return err
	}
	if err := m.markSyncMutation(ctx, run); err != nil {
		return err
	}
	m.mu.Lock()
	current, err := m.lifecycleRecord(destination.Slug)
	if err == nil {
		current.Status, current.Operation, current.Error = "operating", "environment-sync", ""
		err = m.writeRecord(current)
	}
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if err := m.runLifecycleContext(ctx, destination, runtimeServices(destination, "stop")); err != nil {
		return fmt.Errorf("pause destination site: %w", err)
	}
	if selection.Theme || selection.Plugins || selection.Uploads {
		if err := m.syncPhase(ctx, run, "copying files"); err != nil {
			return err
		}
		if err := m.syncSelectedDirectoriesFrom(ctx, filepath.Join(work, "files", "public", "wp-content"), theme, destination, selection, run.op.OperationID); err != nil {
			return err
		}
	}
	if selection.Database || len(selection.Tables) != 0 {
		if err := m.syncPhase(ctx, run, "importing database"); err != nil {
			return err
		}
		if err := m.importSyncDatabase(ctx, destination, selection, filepath.Join(work, "database.sql")); err != nil {
			return err
		}
		if err := m.rewriteSyncURLs(ctx, record{Site: Site{URL: manifest.URL}}, destination, selection); err != nil {
			return err
		}
	}
	if err := m.syncPhase(ctx, run, "resuming destination"); err != nil {
		return err
	}
	if err := m.runLifecycleContext(ctx, destination, runtimeServices(destination, "up", "-d", "--no-deps")); err != nil {
		return fmt.Errorf("resume destination site: %w", err)
	}
	if err := m.checkReady(ctx, destination); err != nil {
		return fmt.Errorf("verify resumed destination: %w", err)
	}
	return nil
}

// UploadDistributedSyncBundle receives a verified bundle while retaining the destination fence.
func (m *Manager) UploadDistributedSyncBundle(slug string, req DistributedSyncFenceRequest, size int64, digest string, body io.Reader) (DistributedSyncExportStatus, error) {
	if err := validateDistributedFence(slug, req); err != nil || req.Role != "destination" ||
		!validRestoreReceipt(req.OperationID, size, digest) {
		return DistributedSyncExportStatus{}, ErrInvalid
	}
	req.OperationID = strings.ToLower(req.OperationID)
	operation, err := m.emergency.begin(m.ctx, slug)
	if err != nil {
		return DistributedSyncExportStatus{}, err
	}
	defer m.emergency.finish(operation)
	m.mu.Lock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		m.mu.Unlock()
		return DistributedSyncExportStatus{}, err
	}
	root := groupRoot(rec)
	if err := m.emergency.attach(operation, root); err != nil {
		m.mu.Unlock()
		return DistributedSyncExportStatus{}, err
	}
	op, err := m.readSyncOperation(req.OperationID)
	if err != nil {
		m.mu.Unlock()
		return DistributedSyncExportStatus{}, err
	}
	run := m.syncRuns[root]
	if !matchesDistributedFence(op, root, req) || op.Resolved || op.CancelRequested || op.State != "running" ||
		run == nil || run.op.OperationID != op.OperationID || run.op.State != "running" || run.op.CancelRequested || run.cancel != nil || run.transfers != 0 {
		m.mu.Unlock()
		return DistributedSyncExportStatus{}, ErrConflict
	}
	if op.Phase == "received" {
		m.mu.Unlock()
		if op.BundleSize != size || op.BundleSHA256 != digest {
			return DistributedSyncExportStatus{}, ErrConflict
		}
		return distributedExportStatus(op), nil
	}
	if op.Phase != "fenced" {
		m.mu.Unlock()
		return DistributedSyncExportStatus{}, ErrConflict
	}
	if op.SafetyBackupID == "" {
		m.mu.Unlock()
		return DistributedSyncExportStatus{}, fmt.Errorf("%w: destination safety backup is required", ErrConflict)
	}
	safety, err := m.readBackup(slug, op.SafetyBackupID)
	if err != nil {
		m.mu.Unlock()
		return DistributedSyncExportStatus{}, err
	}
	if safety.State != "succeeded" || !validRestoreReceipt(safety.OperationID, safety.Size, safety.SHA256) || rec.Status != "ready" {
		m.mu.Unlock()
		return DistributedSyncExportStatus{}, fmt.Errorf("%w: destination safety backup is not confirmed", ErrConflict)
	}
	op.Phase = "receiving"
	run.op = op
	if err := m.writeSyncOperation(op); err != nil {
		run.op.State = "failed"
		m.mu.Unlock()
		return DistributedSyncExportStatus{}, err
	}
	ctx, cancel := context.WithCancel(operation.ctx)
	run.cancel = cancel
	m.jobs.Add(1)
	m.mu.Unlock()
	defer m.jobs.Done()
	defer cancel()

	path := m.syncOperationPath(req.OperationID, ".incoming")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	created := err == nil
	if err == nil {
		hash := sha256.New()
		reader := &contextReader{ctx: ctx, reader: body}
		var count int64
		count, err = io.CopyN(io.MultiWriter(file, hash), reader, size)
		if err == nil {
			var extra [1]byte
			n, readErr := reader.Read(extra[:])
			if n != 0 || (readErr != nil && !errors.Is(readErr, io.EOF)) {
				err = fmt.Errorf("%w: bundle size mismatch", ErrInvalid)
			} else if readErr == nil {
				err = errors.New("bundle stream did not terminate")
			}
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			err = fmt.Errorf("%w: bundle size mismatch", ErrInvalid)
		}
		if err == nil && (count != size || hex.EncodeToString(hash.Sum(nil)) != digest) {
			err = fmt.Errorf("%w: bundle checksum mismatch", ErrInvalid)
		}
		err = errors.Join(err, file.Sync(), file.Close())
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	err = errors.Join(err, ctx.Err())
	if run.op.CancelRequested && err == nil {
		err = context.Canceled
	}
	if err == nil {
		err = os.Link(path, m.syncOperationPath(req.OperationID, ".bundle"))
		if err == nil {
			err = os.Remove(path)
		}
	}
	if err != nil {
		if created {
			err = errors.Join(err, removeSyncFile(path))
		}
		message := "Selective synchronization upload failed or was interrupted. Inspect the worker before releasing the fence."
		run.op.State, run.op.Error, run.op.Phase = "failed", &message, "failed"
	} else {
		run.op.BundleSize, run.op.BundleSHA256, run.op.Phase = size, digest, "received"
	}
	if writeErr := m.writeSyncOperation(run.op); writeErr != nil {
		run.op.State = "failed"
		err = errors.Join(err, writeErr)
	}
	run.cancel = nil
	if err != nil {
		return DistributedSyncExportStatus{}, err
	}
	return distributedExportStatus(run.op), nil
}
