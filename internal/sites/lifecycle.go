package sites

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/apps"
	"github.com/mirror-and-mountain/aeris-worker/internal/stack"
)

// Operate starts, stops or removes a site's containers without deleting its data.
func (m *Manager) Operate(slug, action string) (Site, error) {
	operation, err := m.emergency.begin(m.ctx, slug)
	if err != nil {
		return Site{}, err
	}
	defer m.emergency.finish(operation)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := operation.ctx.Err(); err != nil {
		return Site{}, err
	}
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return Site{}, err
	}
	if err := m.syncConflictLocked(rec); err != nil {
		return Site{}, err
	}
	if rec.Status == "provisioning" || rec.Status == "operating" || rec.Status == "purging" || rec.Status == "purge_failed" {
		return Site{}, fmt.Errorf("%w: %s", ErrConflict, rec.Status)
	}
	if rec.Status != "ready" && rec.Status != "stopped" && rec.Status != "removed" && rec.Status != "failed" {
		return Site{}, fmt.Errorf("%w: unknown site state", ErrConflict)
	}

	var args []string
	switch action {
	case "start":
		if rec.demoExpired(time.Now()) {
			return Site{}, fmt.Errorf("%w: expired demo sites cannot be restarted", ErrConflict)
		}
		if rec.Status != "stopped" && rec.Status != "removed" {
			return Site{}, fmt.Errorf("%w: only stopped or removed sites can be started", ErrConflict)
		}
		if err := m.admitStartLocked(rec); err != nil {
			return Site{}, err
		}
		args = []string{"up", "-d", "--build"}
		if err := m.setUptimeStoppedLocked(slug, false); err != nil {
			return Site{}, err
		}
	case "stop":
		if rec.Status == "stopped" || rec.Status == "removed" {
			site, err := m.observeRuntimeLocked(rec)
			if err != nil {
				return Site{}, err
			}
			if site.Status != "stopped" && site.Status != "removed" {
				return Site{}, fmt.Errorf("%w: environment containers are not stopped", ErrConflict)
			}
			rec, err = m.readRecord(slug)
			if err != nil {
				return Site{}, err
			}
			if err := m.setUptimeStoppedLocked(slug, true); err != nil {
				return Site{}, err
			}
			return m.siteWithReservationLocked(rec)
		}
		args = []string{"stop"}
	case "remove":
		if rec.Status == "removed" {
			site, err := m.observeRuntimeLocked(rec)
			if err != nil {
				return Site{}, err
			}
			if site.Status != "removed" {
				return Site{}, fmt.Errorf("%w: environment containers are not removed", ErrConflict)
			}
			rec, err = m.readRecord(slug)
			if err != nil {
				return Site{}, err
			}
			if err := m.setUptimeStoppedLocked(slug, true); err != nil {
				return Site{}, err
			}
			return m.siteWithReservationLocked(rec)
		}
		args = []string{"down", "--remove-orphans"}
	default:
		return Site{}, fmt.Errorf("%w: unknown lifecycle action", ErrInvalid)
	}

	previousStatus, previousError := rec.Status, rec.Error
	rec.Status = "operating"
	rec.ConfirmedStopped = false
	rec.Error = ""
	if err := m.writeRecord(rec); err != nil {
		return Site{}, err
	}
	if action != "start" && rec.SSH.State != "" && rec.SSH.State != "disabled" {
		if err := m.runSSHContext(operation.ctx, rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard); err != nil {
			rec.Status = "failed"
			rec.Error = "Failed to stop SSH; inspect the site before recovery."
			return Site{}, errors.Join(fmt.Errorf("stop SSH sidecar: %w", err), m.writeRecord(rec))
		}
	}
	if err := m.runLifecycleContext(operation.ctx, rec, args); err != nil {
		rec.Status = "failed"
		rec.Error = "Lifecycle operation failed; inspect the site and lifecycle log."
		if saveErr := m.writeRecord(rec); saveErr != nil {
			return Site{}, errors.Join(err, saveErr)
		}
		return Site{}, err
	}
	if action == "start" {
		if err := m.checkReady(operation.ctx, rec); err != nil {
			rec.Status = "failed"
			rec.Error = "Site did not become ready after starting; inspect the site and lifecycle log."
			if saveErr := m.writeRecord(rec); saveErr != nil {
				return Site{}, errors.Join(fmt.Errorf("site readiness check failed: %w", err), saveErr)
			}
			return Site{}, fmt.Errorf("site readiness check failed: %w", err)
		}
		if rec.SSH.State == "enabled" {
			if err := m.startSSHContext(operation.ctx, rec); err != nil {
				rec.Status = "failed"
				rec.Error = "SSH did not start; inspect the site before recovery."
				cleanup := m.runSSHContext(operation.ctx, rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard)
				return Site{}, errors.Join(fmt.Errorf("start SSH sidecar: %w", err), cleanup, m.writeRecord(rec))
			}
		}
		rec.Status = "ready"
		rec.Error = ""
	} else if previousStatus != "failed" {
		rec.Status = map[string]string{"stop": "stopped", "remove": "removed"}[action]
		rec.Error = ""
	} else {
		rec.Status, rec.Error = previousStatus, previousError
	}
	if err := operation.ctx.Err(); err != nil {
		rec.Status, rec.ConfirmedStopped = "failed", false
		rec.Error = "Lifecycle operation interrupted; inspect the site before recovery."
		return Site{}, errors.Join(err, m.writeRecord(rec))
	}
	if err := m.writeRecord(rec); err != nil {
		return Site{}, err
	}
	if action != "start" && previousStatus != "failed" {
		site, err := m.observeRuntimeLocked(rec)
		if err != nil || (site.Status != "stopped" && site.Status != "removed") {
			rec.Status, rec.ConfirmedStopped = "failed", false
			rec.Error = "Container stop could not be confirmed; inspect the site before recovery."
			return Site{}, errors.Join(fmt.Errorf("confirm stopped containers: %w", ErrConflict), err, m.writeRecord(rec))
		}
		rec, err = m.readRecord(slug)
		if err != nil {
			return Site{}, err
		}
		if err := m.setUptimeStoppedLocked(slug, true); err != nil {
			return Site{}, err
		}
		return m.siteWithReservationLocked(rec)
	}
	if action != "start" {
		if err := m.setUptimeStoppedLocked(slug, true); err != nil {
			return Site{}, err
		}
	}
	return m.siteWithReservationLocked(rec)
}

// Decommission removes a site's containers without deleting its volumes or
// worker data. A stale "removed" record is reconciled if containers reappear.
func (m *Manager) Decommission(slug string) (Site, error) {
	m.mu.Lock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		m.mu.Unlock()
		return Site{}, err
	}
	if err := m.syncConflictLocked(rec); err != nil {
		m.mu.Unlock()
		return Site{}, err
	}
	if rec.Status == "removed" {
		rec.Status = "stopped"
		rec.Error = ""
		if err := m.writeRecord(rec); err != nil {
			m.mu.Unlock()
			return Site{}, err
		}
	}
	m.mu.Unlock()
	return m.Operate(slug, "remove")
}

// Purge permanently deletes site containers, volumes and the private site directory.
func (m *Manager) Purge(slug, confirmation string) error {
	if !slugPattern.MatchString(slug) || confirmation != slug {
		return fmt.Errorf("%w: confirmation must exactly match the site slug", ErrInvalid)
	}
	operation, err := m.emergency.begin(m.ctx, slug)
	if err != nil {
		return err
	}
	defer m.emergency.finish(operation)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := operation.ctx.Err(); err != nil {
		return err
	}
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return err
	}
	if err := m.syncConflictLocked(rec); err != nil {
		return err
	}
	if rec.Status == "provisioning" || rec.Status == "operating" || rec.Status == "purging" {
		return fmt.Errorf("%w: %s", ErrConflict, rec.Status)
	}
	if rec.ManagedIngress {
		return fmt.Errorf("%w: remove and confirm managed ingress before deleting this site", ErrConflict)
	}
	if rec.Resources.DiskMB > 0 && (m.quota == nil || rec.QuotaProjectID == 0 || rec.QuotaState != "active") {
		return fmt.Errorf("%w: disk quota ownership is uncertain; inspect before deleting", ErrConflict)
	}
	if rec.SourceSiteSlug == "" {
		sites, err := m.listLocked()
		if err != nil {
			return err
		}
		for _, site := range sites {
			if site.SourceSiteSlug == slug {
				return fmt.Errorf("%w: remove child environments before deleting their root", ErrConflict)
			}
		}
	}
	rec.Status = "purging"
	rec.Error = ""
	if err := m.writeRecord(rec); err != nil {
		return err
	}
	teardown := rec
	if _, err := rec.Resources.total(rec.Environment); err != nil {
		teardown.Resources = DefaultAllocation(rec.Environment)
	}
	if rec.SSH.State != "" && rec.SSH.State != "disabled" {
		if err := m.runSSHContext(operation.ctx, teardown, []string{"rm", "-s", "-f", "ssh"}, io.Discard); err != nil {
			return m.purgeFailure(rec, fmt.Errorf("stop SSH sidecar: %w", err))
		}
	}
	if err := m.runLifecycleContext(operation.ctx, teardown, []string{"down", "--volumes", "--remove-orphans"}); err != nil {
		return m.purgeFailure(rec, err)
	}
	if err := operation.ctx.Err(); err != nil {
		return m.purgeFailure(rec, err)
	}
	if rec.SourceSiteSlug == "" && rec.SyncNetwork != "" {
		if err := m.removeSyncNetwork(rec); err != nil {
			return m.purgeFailure(rec, fmt.Errorf("remove sync network: %w", err))
		}
	}

	dir := filepath.Join(m.root, slug)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return m.purgeFailure(rec, err)
	}
	for _, entry := range entries {
		if err := operation.ctx.Err(); err != nil {
			return m.purgeFailure(rec, err)
		}
		if entry.Name() == "site.json" {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return m.purgeFailure(rec, err)
		}
	}
	if rec.Resources.DiskMB > 0 {
		if err := operation.ctx.Err(); err != nil {
			return m.purgeFailure(rec, err)
		}
		if err := m.quota.clear(rec.QuotaProjectID, rec.Resources.DiskMB); err != nil {
			return m.purgeFailure(rec, err)
		}
	}
	if err := operation.ctx.Err(); err != nil {
		return m.purgeFailure(rec, err)
	}
	if err := os.Remove(filepath.Join(dir, "site.json")); err != nil {
		return m.purgeFailure(rec, err)
	}
	if err := os.Remove(dir); err != nil {
		if saveErr := m.writeRecord(rec); saveErr != nil {
			return errors.Join(fmt.Errorf("remove site directory: %w", err), saveErr)
		}
		return m.purgeFailure(rec, err)
	}
	return nil
}

func (m *Manager) purgeFailure(rec record, err error) error {
	rec.Status = "purge_failed"
	rec.Error = "Deletion did not complete; inspect the site and lifecycle log before retrying."
	if saveErr := m.writeRecord(rec); saveErr != nil {
		return errors.Join(fmt.Errorf("delete site data: %w", err), saveErr)
	}
	return fmt.Errorf("delete site data: %w", err)
}

func (m *Manager) lifecycleRecord(slug string) (record, error) {
	return m.lifecycleRecordWithVerification(slug, true)
}

func (m *Manager) emergencyRecord(slug string) (record, error) {
	return m.lifecycleRecordWithVerification(slug, false)
}

func (m *Manager) lifecycleRecordWithVerification(slug string, verifyRuntime bool) (record, error) {
	if !slugPattern.MatchString(slug) {
		return record{}, ErrNotFound
	}
	info, err := os.Lstat(filepath.Join(m.root, slug))
	if errors.Is(err, os.ErrNotExist) {
		return record{}, ErrNotFound
	}
	if err != nil {
		return record{}, fmt.Errorf("inspect site directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return record{}, errors.New("site directory is not a real directory")
	}
	read := m.readRecord
	if !verifyRuntime {
		read = m.readRecordUnchecked
	}
	rec, err := read(slug)
	if err != nil {
		return record{}, err
	}
	prefix := "aeris-" + slug + "-"
	suffix := strings.TrimPrefix(rec.Project, prefix)
	if !strings.HasPrefix(rec.Project, prefix) || len(suffix) != 12 || strings.Trim(suffix, "0123456789abcdef") != "" {
		return record{}, errors.New("invalid site project identifier")
	}
	if rec.SyncNetwork != "" {
		networkSuffix := strings.TrimPrefix(rec.SyncNetwork, "aeris-sync-")
		if rec.SyncNetwork != "aeris-sync-"+networkSuffix || len(networkSuffix) != 12 || strings.Trim(networkSuffix, "0123456789abcdef") != "" || rec.SyncAlias != "sync-"+suffix {
			return record{}, errors.New("invalid site sync network")
		}
	}
	return rec, nil
}

func (m *Manager) runLifecycle(rec record, operation []string) error {
	return m.runLifecycleContext(m.ctx, rec, operation)
}

func runtimeServices(rec record, args ...string) []string {
	args = append(args, appService)
	if rec.Environment == "" || rec.Environment == "development" {
		args = append(args, testDatabaseService)
	}
	return args
}

func (m *Manager) runLifecycleContext(ctx context.Context, rec record, operation []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	output, err := os.OpenFile(filepath.Join(m.root, rec.Slug, "lifecycle.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("open lifecycle log: %w", err)
	}
	args := m.composeArgs(rec, siteLayers(rec)...)
	args = append(args, operation...)
	runErr := m.runner.Run(ctx, m.engine, args, m.environment(rec, Request{}), output)
	closeErr := output.Close()
	if runErr != nil || closeErr != nil {
		return fmt.Errorf("site lifecycle operation failed; inspect lifecycle.log: %w", errors.Join(runErr, closeErr))
	}
	return nil
}

// WorkerIsRunning checks the worker's advisory data lock without changing
// site/container state.
func WorkerIsRunning(root string) (bool, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return false, fmt.Errorf("resolve data directory: %w", err)
	}
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect data directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return false, errors.New("data directory must be a private real directory")
	}
	lockPath := filepath.Join(root, ".worker.lock")
	lockInfo, err := os.Lstat(lockPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect worker lock: %w", err)
	}
	if !lockInfo.Mode().IsRegular() || lockInfo.Mode()&os.ModeSymlink != 0 {
		return false, errors.New("worker lock must be a regular, non-symlink file")
	}
	lock, err := os.OpenFile(lockPath, os.O_RDWR, 0600)
	if err != nil {
		return false, fmt.Errorf("open worker lock: %w", err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return true, nil
		}
		return false, fmt.Errorf("check worker lock: %w", err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	return false, nil
}

// InspectRunningManagedSites checks only Compose projects recorded in this
// worker's private site directory. It does not create, stop or remove containers.
func InspectRunningManagedSites(ctx context.Context, root, templates, engine string) ([]string, error) {
	lock, err := AcquireWorkerDataLock(root)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	return InspectRunningManagedSitesLocked(ctx, root, templates, engine, lock)
}

type WorkerDataLock struct {
	root string
	file *os.File
}

// AcquireWorkerDataLock reserves the worker data directory against worker
// startup while maintenance checks or changes are in progress.
func AcquireWorkerDataLock(root string) (*WorkerDataLock, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve data directory: %w", err)
	}
	info, err := os.Lstat(root)
	if err != nil {
		return nil, fmt.Errorf("inspect data directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("data directory must be a private real directory")
	}
	lockPath := filepath.Join(root, ".worker.lock")
	lockInfo, err := os.Lstat(lockPath)
	var file *os.File
	if errors.Is(err, os.ErrNotExist) {
		file, err = os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	} else if err == nil && lockInfo.Mode().IsRegular() && lockInfo.Mode()&os.ModeSymlink == 0 {
		file, err = os.OpenFile(lockPath, os.O_RDWR, 0600)
	} else if err == nil {
		return nil, errors.New("worker lock must be a regular, non-symlink file")
	}
	if err != nil {
		return nil, fmt.Errorf("open worker lock: %w", err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, fmt.Errorf("worker is running; maintenance cannot proceed: %w", err)
	}
	return &WorkerDataLock{root: root, file: file}, nil
}

func (lock *WorkerDataLock) Close() error {
	if lock == nil || lock.file == nil {
		return nil
	}
	unlockErr := syscall.Flock(int(lock.file.Fd()), syscall.LOCK_UN)
	closeErr := lock.file.Close()
	lock.file = nil
	return errors.Join(unlockErr, closeErr)
}

// ValidateWorkerDataDirectory recognizes a private data store created by
// Aeris without contacting a container engine or changing its contents.
func ValidateWorkerDataDirectory(root string) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("resolve data directory: %w", err)
	}
	info, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("inspect data directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return errors.New("data directory must be a private real directory")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("list data directory: %w", err)
	}
	lockFound := false
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		entryInfo, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("inspect data entry %s: %w", entry.Name(), err)
		}
		if entry.Name() == ".worker.lock" {
			if !entryInfo.Mode().IsRegular() || entryInfo.Mode()&os.ModeSymlink != 0 ||
				entryInfo.Mode().Perm()&0077 != 0 {
				return errors.New("worker lock must be a private regular file")
			}
			lockFound = true
			continue
		}
		if entry.Name() == runtimeDefaultFile || entry.Name() == siteIdentityFile || entry.Name() == siteIdentityMarker || entry.Name() == siteIdentityJournal {
			if !entryInfo.Mode().IsRegular() || entryInfo.Mode()&os.ModeSymlink != 0 ||
				entryInfo.Mode().Perm()&0077 != 0 {
				return errors.New("worker configuration must be a private regular file")
			}
			continue
		}
		if entry.Name() == ".restores" || entry.Name() == ".emergency-intents" || entry.Name() == ".runtime-releases" || entry.Name() == stack.AssembledDir {
			if !entryInfo.IsDir() || entryInfo.Mode()&os.ModeSymlink != 0 || entryInfo.Mode().Perm()&0077 != 0 {
				return errors.New("worker state directory must be private and real")
			}
			continue
		}
		if !entryInfo.IsDir() || entryInfo.Mode()&os.ModeSymlink != 0 || !slugPattern.MatchString(entry.Name()) {
			return fmt.Errorf("data directory contains an unrelated or unsafe entry: %s", entry.Name())
		}
		recordPath := filepath.Join(path, "site.json")
		recordInfo, err := os.Lstat(recordPath)
		if err != nil || !recordInfo.Mode().IsRegular() || recordInfo.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("site %s metadata must be a regular, non-symlink file", entry.Name())
		}
		data, err := os.ReadFile(recordPath)
		if err != nil {
			return fmt.Errorf("read site %s metadata: %w", entry.Name(), err)
		}
		var rec record
		if err := json.Unmarshal(data, &rec); err != nil {
			return fmt.Errorf("decode site %s metadata: %w", entry.Name(), err)
		}
		if rec.Slug != entry.Name() || !ownedProjectName(rec.Project, rec.Slug) {
			return fmt.Errorf("site %s has invalid Aeris ownership metadata", entry.Name())
		}
		if rec.SyncNetwork != "" && !ownedSyncNetwork(rec.SyncNetwork, rec.Project, rec.SyncAlias) {
			return fmt.Errorf("site %s has invalid Aeris sync network metadata", entry.Name())
		}
	}
	if !lockFound {
		return errors.New("data directory has no Aeris worker lock marker")
	}
	return nil
}

// InspectRunningManagedSitesLocked requires a lock from AcquireWorkerDataLock
// and keeps it held while it refreshes the assembled environment templates and
// runs read-only Compose inspections.
func InspectRunningManagedSitesLocked(ctx context.Context, root, templates, engine string, lock *WorkerDataLock) ([]string, error) {
	if root == "" || templates == "" || (engine != "podman" && engine != "docker") {
		return nil, errors.New("set AERIS_DATA_DIR, AERIS_TEMPLATES_DIR and a supported AERIS_CONTAINER_ENGINE")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve data directory: %w", err)
	}
	if lock == nil || lock.file == nil || lock.root != root {
		return nil, errors.New("a lock for the worker data directory is required")
	}
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect data directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("data directory must be a private real directory")
	}
	if err := stack.Prepare(templates, root); err != nil {
		return nil, fmt.Errorf("prepare environment templates: %w", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("list site directories: %w", err)
	}
	var running []string
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if !slugPattern.MatchString(entry.Name()) {
			return nil, fmt.Errorf("unexpected directory in worker data: %s", entry.Name())
		}
		dir := filepath.Join(root, entry.Name())
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("site directory %s is not a real directory", entry.Name())
		}
		recordPath := filepath.Join(dir, "site.json")
		recordInfo, err := os.Lstat(recordPath)
		if err != nil || !recordInfo.Mode().IsRegular() || recordInfo.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("site %s metadata must be a regular, non-symlink file", entry.Name())
		}
		data, err := os.ReadFile(recordPath)
		if err != nil {
			return nil, fmt.Errorf("read site %s metadata: %w", entry.Name(), err)
		}
		var rec record
		if err := json.Unmarshal(data, &rec); err != nil {
			return nil, fmt.Errorf("decode site %s metadata: %w", entry.Name(), err)
		}
		if rec.Slug != entry.Name() || !ownedProjectName(rec.Project, rec.Slug) {
			return nil, fmt.Errorf("site %s has invalid ownership metadata", entry.Name())
		}
		if rec.SyncNetwork != "" && !ownedSyncNetwork(rec.SyncNetwork, rec.Project, rec.SyncAlias) {
			return nil, fmt.Errorf("site %s has invalid sync network metadata", entry.Name())
		}
		if _, ok := apps.Lookup(rec.Application); !ok {
			return nil, fmt.Errorf("site %s has an unknown application", entry.Name())
		}
		args := append([]string{"compose", "-p", rec.Project}, stack.ComposeFiles(stack.Dir(root, rec.Application), rec.Application, siteLayers(rec)...)...)
		args = append(args, "ps", "-q", "--status", "running")
		var output bytes.Buffer
		envManager := &Manager{root: root, siteUID: "33", siteGID: "33"}
		if err := (commandRunner{}).Run(ctx, engine, args, envManager.environment(rec, Request{}), &output); err != nil {
			return nil, fmt.Errorf("inspect managed site %s containers: %w", rec.Slug, err)
		}
		if strings.TrimSpace(output.String()) != "" {
			running = append(running, rec.Slug)
		}
	}
	return running, nil
}

func ownedProjectName(project, slug string) bool {
	prefix := "aeris-" + slug + "-"
	suffix := strings.TrimPrefix(project, prefix)
	return strings.HasPrefix(project, prefix) && len(suffix) == 12 && strings.Trim(suffix, "0123456789abcdef") == ""
}

func ownedSyncNetwork(network, project, alias string) bool {
	projectSuffix := project[strings.LastIndex(project, "-")+1:]
	networkSuffix := strings.TrimPrefix(network, "aeris-sync-")
	return network == "aeris-sync-"+networkSuffix && len(networkSuffix) == 12 &&
		strings.Trim(networkSuffix, "0123456789abcdef") == "" && alias == "sync-"+projectSuffix
}
