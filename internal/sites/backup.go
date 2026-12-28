package sites

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/apps"
	"github.com/mirror-and-mountain/aeris-worker/internal/backup"
)

// BackupStatus describes a worker-side, temporary backup operation.
type BackupStatus struct {
	OperationID string  `json:"operation_id"`
	SiteSlug    string  `json:"site_slug"`
	State       string  `json:"state"`
	Phase       string  `json:"phase"`
	Size        int64   `json:"size"`
	SHA256      string  `json:"sha256,omitempty"`
	Error       *string `json:"error"`
	KeepStopped bool    `json:"keep_stopped"`
}

func (m *Manager) backupDir(slug string) string {
	return filepath.Join(m.root, slug, "backup-operations")
}

func (m *Manager) backupPath(slug, id, suffix string) string {
	return filepath.Join(m.backupDir(slug), strings.ToLower(id)+suffix)
}

func (m *Manager) readBackup(slug, id string) (BackupStatus, error) {
	return m.readBackupWithRuntimeRecovery(slug, id, false)
}

func (m *Manager) readBackupWithRuntimeRecovery(slug, id string, recovery bool) (BackupStatus, error) {
	var op BackupStatus
	if !slugPattern.MatchString(slug) || !operationIDPattern.MatchString(id) {
		return op, ErrInvalid
	}
	if _, err := m.lifecycleRecord(slug); err != nil {
		if !recovery {
			return op, err
		}
		if _, recoveryErr := m.runtimeRecoveryRecord(slug); recoveryErr != nil {
			return op, errors.Join(err, recoveryErr)
		}
	}
	dirInfo, err := os.Lstat(m.backupDir(slug))
	if errors.Is(err, os.ErrNotExist) {
		return op, ErrNotFound
	}
	if err != nil {
		return op, err
	}
	if !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 || dirInfo.Mode().Perm()&0077 != 0 {
		return op, errors.New("backup operations directory must be private")
	}
	file := m.backupPath(slug, id, ".json")
	info, err := os.Lstat(file)
	if errors.Is(err, os.ErrNotExist) {
		return op, ErrNotFound
	}
	if err != nil {
		return op, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 16384 {
		return op, errors.New("invalid private backup operation")
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return op, err
	}
	if json.Unmarshal(data, &op) != nil || op.OperationID != strings.ToLower(id) || op.SiteSlug != slug {
		return op, errors.New("invalid backup operation metadata")
	}
	switch op.State {
	case "queued", "running", "succeeded", "failed", "deleted":
	default:
		return op, errors.New("invalid backup operation state")
	}
	return op, nil
}

func (m *Manager) writeBackup(op BackupStatus) error {
	data, err := json.Marshal(op)
	if err != nil {
		return err
	}
	dir := m.backupDir(op.SiteSlug)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return errors.New("backup operations directory must be private")
	}
	return writePrivateFile(m.backupPath(op.SiteSlug, op.OperationID, ".json"), data)
}

// StartBackup reserves a single idempotent backup before pausing the site.
func (m *Manager) StartBackup(slug, id string) (BackupStatus, error) {
	return m.StartBackupWithOptions(slug, id, false)
}

func (m *Manager) StartBackupWithOptions(slug, id string, keepStopped bool) (BackupStatus, error) {
	return m.startBackup(slug, id, keepStopped, nil)
}

// StartDistributedSyncSafetyBackup binds a destination backup to a held synchronization fence.
func (m *Manager) StartDistributedSyncSafetyBackup(slug, id string, req DistributedSyncFenceRequest) (BackupStatus, error) {
	if err := validateDistributedFence(slug, req); err != nil || req.Role != "destination" {
		return BackupStatus{}, ErrInvalid
	}
	req.OperationID = strings.ToLower(req.OperationID)
	return m.startBackup(slug, id, false, &req)
}

func (m *Manager) startBackup(slug, id string, keepStopped bool, syncReq *DistributedSyncFenceRequest) (BackupStatus, error) {
	if !slugPattern.MatchString(slug) || !operationIDPattern.MatchString(id) {
		return BackupStatus{}, ErrInvalid
	}
	id = strings.ToLower(id)
	operation, err := m.emergency.begin(m.ctx, slug)
	if err != nil {
		return BackupStatus{}, err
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
		return BackupStatus{}, err
	}
	var syncRun *portalSyncRun
	if syncReq != nil {
		rec, err := m.lifecycleRecord(slug)
		if err != nil {
			return BackupStatus{}, err
		}
		root := groupRoot(rec)
		op, err := m.readSyncOperation(syncReq.OperationID)
		if err != nil {
			return BackupStatus{}, err
		}
		syncRun = m.syncRuns[root]
		if !matchesDistributedFence(op, root, *syncReq) || op.Resolved || op.State != "running" ||
			op.CancelRequested || op.Phase != "fenced" || syncRun == nil || syncRun.op.OperationID != op.OperationID ||
			syncRun.op.State != "running" || syncRun.op.CancelRequested || syncRun.cancel != nil ||
			(op.SafetyBackupID != "" && op.SafetyBackupID != id) {
			return BackupStatus{}, ErrConflict
		}
		if op.SafetyBackupID == "" {
			if _, err := m.readBackup(slug, id); err == nil {
				return BackupStatus{}, fmt.Errorf("%w: safety backup predates the synchronization fence", ErrConflict)
			} else if !errors.Is(err, ErrNotFound) {
				return BackupStatus{}, err
			}
			op.SafetyBackupID = id
			syncRun.op = op
			if err := m.writeSyncOperation(op); err != nil {
				syncRun.op.State = "failed"
				return BackupStatus{}, err
			}
		}
	}
	if existing, err := m.readBackup(slug, id); err == nil {
		if existing.KeepStopped != keepStopped {
			return BackupStatus{}, fmt.Errorf("%w: backup options do not match", ErrConflict)
		}
		return existing, nil
	} else if !errors.Is(err, ErrNotFound) {
		return BackupStatus{}, err
	}
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return BackupStatus{}, err
	}
	if syncReq == nil {
		if err := m.syncConflictLocked(rec); err != nil {
			return BackupStatus{}, err
		}
	}
	wasStopped := rec.Status == "stopped" || rec.Status == "removed"
	if (rec.Status != "ready" && !(wasStopped && keepStopped)) || (rec.SSH.State != "" && rec.SSH.State != "disabled" && rec.SSH.State != "enabled") {
		return BackupStatus{}, fmt.Errorf("%w: a ready site or a stopped site with keep_stopped and settled SSH is required", ErrConflict)
	}
	if wasStopped {
		site, err := m.observeRuntimeLocked(rec)
		if err != nil {
			return BackupStatus{}, err
		}
		if site.Status != "stopped" && site.Status != "removed" {
			return BackupStatus{}, fmt.Errorf("%w: environment containers are not stopped", ErrConflict)
		}
		rec, err = m.lifecycleRecord(slug)
		if err != nil {
			return BackupStatus{}, err
		}
		if err := m.admitStartLocked(rec); err != nil {
			return BackupStatus{}, err
		}
	}
	if _, ok := m.runner.(splitRunner); !ok {
		return BackupStatus{}, errors.New("runner cannot separate database export and diagnostics")
	}
	if err := m.assertReservationsWithinBudget(); err != nil {
		return BackupStatus{}, err
	}
	previousStatus := rec.Status
	rec.Status, rec.Operation, rec.Error, rec.ConfirmedStopped = "operating", "backup", "", false
	if err := m.writeRecord(rec); err != nil {
		return BackupStatus{}, err
	}
	op := BackupStatus{OperationID: id, SiteSlug: slug, State: "queued", Phase: "queued", KeepStopped: keepStopped}
	if err := m.writeBackup(op); err != nil {
		rec.Status, rec.Operation = previousStatus, ""
		return BackupStatus{}, errors.Join(err, m.writeRecord(rec))
	}
	if err := operation.ctx.Err(); err != nil {
		rec.Status, rec.Error = "failed", "Backup interrupted; inspect the site before recovery."
		op.State, op.Phase = "failed", "failed"
		op.Error = &rec.Error
		return BackupStatus{}, errors.Join(err, m.writeRecord(rec), m.writeBackup(op))
	}
	m.jobs.Add(1)
	if syncRun != nil {
		syncRun.transfers++
	}
	transferred = true
	go func() {
		defer m.jobs.Done()
		defer m.emergency.finish(operation)
		if syncRun != nil {
			defer func() {
				m.mu.Lock()
				syncRun.transfers--
				m.mu.Unlock()
			}()
		}
		m.runBackup(operation.ctx, rec, op, wasStopped)
	}()
	return op, nil
}

// BackupStatus returns a durable backup operation without exposing site data.
func (m *Manager) BackupStatus(slug, id string) (BackupStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.readBackup(slug, id)
}

// OpenBackup opens a completed private bundle for streaming to the portal.
func (m *Manager) OpenBackup(slug, id string) (*os.File, BackupStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	op, err := m.readBackup(slug, id)
	if err != nil {
		return nil, op, err
	}
	if op.State != "succeeded" {
		return nil, op, fmt.Errorf("%w: backup is not complete", ErrConflict)
	}
	name := m.backupPath(slug, id, ".tar.gz")
	info, err := os.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != op.Size {
		return nil, op, errors.New("private backup bundle is missing or invalid")
	}
	file, err := os.Open(name)
	return file, op, err
}

// DeleteBackup removes a completed worker-side temporary bundle.
func (m *Manager) DeleteBackup(slug, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return err
	}
	if run := m.syncRuns[groupRoot(rec)]; run != nil && run.op.Mode == "distributed" &&
		run.op.Role == "destination" && run.op.DestinationSlug == slug &&
		run.op.SafetyBackupID == strings.ToLower(id) {
		return fmt.Errorf("%w: backup is required by an unresolved synchronization", ErrConflict)
	}
	if rec.RuntimeUpgradeID == strings.ToLower(id) {
		return fmt.Errorf("%w: backup is required by an unresolved runtime upgrade", ErrConflict)
	}
	op, err := m.readBackup(slug, id)
	if err != nil {
		return err
	}
	if op.State == "queued" || op.State == "running" {
		return fmt.Errorf("%w: backup is still running", ErrConflict)
	}
	if err := os.Remove(m.backupPath(slug, id, ".tar.gz")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	op.State, op.Phase, op.Size, op.SHA256 = "deleted", "deleted", 0, ""
	return m.writeBackup(op)
}

func (m *Manager) backupPhase(ctx context.Context, op *BackupStatus, phase string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	op.State, op.Phase = "running", phase
	return m.writeBackup(*op)
}

func (m *Manager) runBackup(ctx context.Context, rec record, op BackupStatus, wasStopped bool) {
	var err error
	if wasStopped {
		err = m.runLifecycleContext(ctx, rec, []string{"up", "-d", "--wait", databaseService})
	}
	if err == nil {
		err = m.createBackup(ctx, rec, &op, wasStopped)
	}
	if err == nil && op.KeepStopped {
		err = m.runLifecycleContext(ctx, rec, []string{"stop"})
	} else if err != nil && wasStopped && ctx.Err() == nil {
		err = errors.Join(err, m.runLifecycleContext(ctx, rec, []string{"stop"}))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	err = errors.Join(err, ctx.Err())
	current, readErr := m.lifecycleRecord(rec.Slug)
	if readErr != nil {
		slog.Error("Cannot read site after backup", "site", rec.Slug, "error", readErr)
		op.State, op.Phase = "failed", "failed"
		message := "Backup outcome is uncertain; inspect worker state before retrying."
		op.Error = &message
		if err := m.writeBackup(op); err != nil {
			slog.Error("Cannot record backup outcome", "site", rec.Slug, "operation", op.OperationID, "error", err)
		}
		return
	}
	if err != nil {
		slog.Error("Backup failed", "site", rec.Slug, "operation", op.OperationID, "error", err)
		op.State, op.Phase = "failed", "failed"
		message := "Backup failed. Inspect the worker and site state before retrying."
		op.Error = &message
		current.Status, current.Error = "failed", message
	} else {
		op.State, op.Phase = "succeeded", "complete"
		current.Status, current.Error = "ready", ""
		if op.KeepStopped {
			current.Status = "stopped"
		}
	}

	if ctx.Err() == nil {
		current.Operation = ""
	} else {
		current.ConfirmedStopped = false
	}
	if err := m.writeRecord(current); err != nil {
		slog.Error("Cannot record site state after backup", "site", rec.Slug, "error", err)
		op.State, op.Phase = "failed", "failed"
		message := "Backup outcome is uncertain; inspect worker state before retrying."
		op.Error = &message
	} else if err == nil && op.KeepStopped {
		site, inspectErr := m.observeRuntimeLocked(current)
		if inspectErr != nil || (site.Status != "stopped" && site.Status != "removed") {
			message := "Backup stop could not be confirmed; inspect worker state before retrying."
			op.State, op.Phase, op.Error = "failed", "failed", &message
			current.Status, current.ConfirmedStopped, current.Error = "failed", false, message
			if saveErr := m.writeRecord(current); saveErr != nil {
				slog.Error("Cannot fence unconfirmed backup stop", "site", rec.Slug, "error", saveErr)
			}
		}
	}
	if err := m.writeBackup(op); err != nil {
		slog.Error("Cannot record backup outcome", "site", rec.Slug, "operation", op.OperationID, "error", err)
	}
}

func (m *Manager) recoverBackups() error {
	sites, err := m.listStartupSites()
	if err != nil {
		return err
	}
	for _, site := range sites {
		dir := m.backupDir(site.Slug)
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
			return errors.New("backup operations directory must be private")
		}
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".database-") {
				if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
					return err
				}
				continue
			}
			id := strings.TrimSuffix(entry.Name(), ".json")
			if id == entry.Name() || !operationIDPattern.MatchString(id) {
				continue
			}
			op, err := m.readBackupWithRuntimeRecovery(site.Slug, id, true)
			if err != nil {
				return err
			}
			if op.State == "queued" || op.State == "running" {
				op.State, op.Phase = "failed", "failed"
				message := "Worker restarted during backup. Inspect the site before retrying."
				op.Error = &message
				if err := m.writeBackup(op); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (m *Manager) createBackup(ctx context.Context, rec record, op *BackupStatus, wasStopped bool) (result error) {
	if err := m.backupPhase(ctx, op, "preparing"); err != nil {
		return err
	}
	tablePrefix := ""
	if apps.Supports(rec.Application, apps.WordPressCLI) {
		var err error
		if tablePrefix, err = m.backupTablePrefix(ctx, rec, wasStopped); err != nil {
			return err
		}
	}
	if err := m.backupPhase(ctx, op, "pausing"); err != nil {
		return err
	}
	if !wasStopped && rec.SSH.State == "enabled" {
		if err := m.runSSHContext(ctx, rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard); err != nil {
			return fmt.Errorf("stop SSH for backup: %w", err)
		}
	}
	// Restart even if a stop command partially succeeds.
	defer func() {
		if op.KeepStopped || ctx.Err() != nil {
			return
		}
		resumeErr := m.runLifecycleContext(ctx, rec, runtimeServices(rec, "up", "-d", "--no-deps"))
		if resumeErr == nil {
			resumeErr = m.checkReady(ctx, rec)
		}
		if resumeErr == nil && rec.SSH.State == "enabled" {
			m.mu.Lock()
			current, err := m.lifecycleRecord(rec.Slug)
			if err != nil {
				resumeErr = err
			} else if current.SSH.State == "enabled" {
				resumeErr = m.startSSHContext(ctx, current)
			} else if current.SSH.State != "disabled" && current.SSH.State != "" {
				resumeErr = errors.New("SSH state changed during backup; inspect it before recovery")
			}
			m.mu.Unlock()
		}
		result = errors.Join(result, resumeErr)
	}()
	if !wasStopped {
		if err := m.runLifecycleContext(ctx, rec, runtimeServices(rec, "stop")); err != nil {
			return err
		}
	}
	if err := m.backupPhase(ctx, op, "exporting database"); err != nil {
		return err
	}
	db, err := os.CreateTemp(m.backupDir(rec.Slug), ".database-*")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.Remove(db.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, fmt.Errorf("remove private database export: %w", err))
		}
	}()
	log, err := os.OpenFile(filepath.Join(m.root, rec.Slug, "backup.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return errors.Join(err, db.Close())
	}
	script := `export MYSQL_PWD="$MARIADB_PASSWORD"; exec mariadb-dump --skip-ssl --host=127.0.0.1 --user="$MARIADB_USER" --single-transaction --routines --triggers --events -- "$MARIADB_DATABASE"`
	args := append(m.composeArgs(rec, "compose.yaml"), "exec", "-T", databaseService, "sh", "-c", script)
	runErr := m.runner.(splitRunner).RunSplit(ctx, m.engine, args, m.environment(rec, Request{}), db, log)
	closeErr := errors.Join(db.Close(), log.Close())
	if err := errors.Join(runErr, closeErr); err != nil {
		return fmt.Errorf("export database: %w", err)
	}
	if err := m.backupPhase(ctx, op, "packaging"); err != nil {
		return err
	}
	output, err := os.OpenFile(m.backupPath(rec.Slug, op.OperationID, ".tar.gz"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	env := rec.Environment
	if env == "" {
		env = "development"
	}
	theme := rec.ThemeSlug
	if theme == "" {
		theme = rec.Slug
	}
	manifest := backup.Manifest{Version: backup.FormatVersion, SiteSlug: rec.Slug, Application: rec.Application, ThemeSlug: theme, Environment: env, URL: rec.URL, TablePrefix: tablePrefix, CreatedAt: time.Now().UTC(), RuntimeRecorded: true}
	if rec.Runtime != nil {
		manifest.Runtime = &backup.Runtime{Release: rec.Runtime.Release, SiteUID: rec.Runtime.SiteUID, SiteGID: rec.Runtime.SiteGID}
	}
	writeErr := backup.Write(&contextWriter{ctx: ctx, writer: io.MultiWriter(output, hash)}, filepath.Join(m.root, rec.Slug, "files"), db.Name(), manifest)
	info, statErr := output.Stat()
	syncErr := output.Sync()
	closeErr = output.Close()
	if err := errors.Join(writeErr, statErr, syncErr, closeErr); err != nil {
		return err
	}
	op.Size, op.SHA256 = info.Size(), hex.EncodeToString(hash.Sum(nil))
	return m.backupPhase(ctx, op, "resuming")
}

// backupTablePrefix reads the WordPress table prefix recorded in backup manifests.
func (m *Manager) backupTablePrefix(ctx context.Context, rec record, wasStopped bool) (string, error) {
	prefix := &boundedOutput{limit: 1024}
	if wasStopped {
		args := m.siteComposeArgs(rec, "run", "--rm", "--no-deps", "-T", "--entrypoint", "wp", appService, "--path=/var/www/html/public", "--skip-plugins", "--skip-themes", "config", "get", "table_prefix", "--type=variable")
		if err := m.runner.Run(ctx, m.engine, args, m.environment(rec, Request{}), prefix); err != nil {
			return "", fmt.Errorf("read stopped site configuration: %w", err)
		}
	} else {
		if err := m.runAddressWPContext(ctx, rec, []string{"config", "get", "table_prefix", "--type=variable"}, prefix); err != nil {
			return "", err
		}
	}
	tablePrefix := strings.TrimSpace(prefix.buffer.String())
	if tablePrefix == "" || strings.Trim(tablePrefix, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_") != "" {
		return "", errors.New("invalid WordPress database table prefix")
	}
	return tablePrefix, nil
}
