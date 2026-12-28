package sites

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

func (m *Manager) runtimeUpgradePhase(ctx context.Context, j *runtimeUpgradeJournal, phase string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	rec, err := m.emergencyRecord(j.SiteSlug)
	if err != nil {
		return err
	}
	if rec.RuntimeUpgradeID != j.OperationID {
		return errors.New("runtime upgrade reservation changed")
	}
	j.State, j.Phase = "running", phase
	return m.writeRuntimeUpgrade(*j)
}

func (m *Manager) applyRuntimeUpgrade(ctx context.Context, rec record, j *runtimeUpgradeJournal) (result error) {
	if err := m.runtimeUpgradePhase(ctx, j, "creating safety backup"); err != nil {
		return err
	}
	op := BackupStatus{OperationID: j.BackupID, SiteSlug: rec.Slug, State: "queued", Phase: "queued", KeepStopped: true}
	m.mu.Lock()
	err := m.writeBackup(op)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if err := m.createBackup(ctx, rec, &op, false); err != nil {
		message := "Runtime safety backup failed; inspect the environment before recovery."
		op.State, op.Phase, op.Error = "failed", "failed", &message
		m.mu.Lock()
		saveErr := m.writeBackup(op)
		m.mu.Unlock()
		return errors.Join(fmt.Errorf("create runtime safety backup: %w", err), saveErr)
	}
	op.State, op.Phase = "succeeded", "complete"
	m.mu.Lock()
	err = m.writeBackup(op)
	m.mu.Unlock()
	if err != nil {
		return fmt.Errorf("record runtime safety backup: %w", err)
	}
	if err := m.runtimeUpgradePhase(ctx, j, "verifying safety backup"); err != nil {
		return err
	}
	stage, err := m.verifyRuntimeUpgradeBackup(ctx, rec, op)
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(filepath.Dir(stage)); err != nil {
			result = errors.Join(result, fmt.Errorf("remove private runtime backup staging directory: %w", err))
		}
	}()
	if err := m.runtimeUpgradePhase(ctx, j, "stopping environment"); err != nil {
		return err
	}
	if err := m.stopProjectContainers(ctx, rec.Project); err != nil {
		return err
	}
	if err := m.runtimeUpgradePhase(ctx, j, "preparing fresh database"); err != nil {
		return err
	}
	target, err := m.prepareRuntimeUpgradeDatabase(ctx, rec, j, &runtimeBinding{
		Release: j.Target, SiteUID: j.PreviousRuntime.SiteUID, SiteGID: j.PreviousRuntime.SiteGID,
	}, j.DatabaseDirectory)
	if err != nil {
		return err
	}
	if err := m.runtimeUpgradePhase(ctx, j, "starting fresh database"); err != nil {
		return err
	}
	if err := m.startRuntimeUpgradeDatabase(ctx, target); err != nil {
		return err
	}
	if err := m.runtimeUpgradePhase(ctx, j, "importing safety backup"); err != nil {
		return err
	}
	if err := m.importRuntimeUpgradeDatabase(ctx, target, stage); err != nil {
		return err
	}
	return m.startUpgradedRuntime(ctx, target, j)
}

func (m *Manager) startRuntimeUpgradeDatabase(ctx context.Context, target record) error {
	if target.DNSProxyEnabled {
		if err := m.runLifecycleContext(ctx, target, []string{"build", appService}); err != nil {
			return fmt.Errorf("build runtime image for managed DNS: %w", err)
		}
	}
	return m.runLifecycleContext(ctx, target, []string{"up", "-d", "--wait", databaseService})
}

func (m *Manager) prepareRuntimeUpgradeDatabase(ctx context.Context, rec record, j *runtimeUpgradeJournal, binding *runtimeBinding, name string) (record, error) {
	directory := filepath.Join(m.root, rec.Slug, name)
	if !validRuntimeDatabaseDirectory(name) {
		return record{}, errors.New("invalid fresh runtime database directory")
	}
	if len(rec.RetainedDatabases) >= 128 {
		return record{}, errors.New("too many retained runtime databases for another migration")
	}
	if err := os.Mkdir(directory, 0700); err != nil {
		return record{}, fmt.Errorf("create fresh runtime database: %w", err)
	}
	if rec.Resources.DiskMB > 0 {
		if m.quota == nil || rec.QuotaProjectID == 0 || rec.QuotaState != "active" {
			return record{}, errors.New("runtime database quota ownership is uncertain")
		}
		if err := m.quota.assignDirectory(rec.QuotaProjectID, directory); err != nil {
			return record{}, fmt.Errorf("assign fresh database to disk quota: %w", err)
		}
	}
	target := rec
	target.Runtime = binding
	target.DatabaseDirectory = name
	target.RetainedDatabases = append(append([]string(nil), rec.RetainedDatabases...), name)
	if err := m.verifyUpgradeCompose(ctx, target); err != nil {
		return record{}, err
	}
	m.mu.Lock()
	current, err := m.lifecycleRecord(rec.Slug)
	if err != nil && name == j.RecoveryDirectory && j.RecoveryID != "" {
		current, err = m.runtimeRecoveryRecord(rec.Slug)
	}
	if err == nil && (ctx.Err() != nil || current.RuntimeUpgradeID != j.OperationID) {
		err = errors.New("runtime upgrade reservation changed")
	}
	if err == nil {
		current.Runtime, current.DatabaseDirectory, current.RetainedDatabases = target.Runtime, target.DatabaseDirectory, target.RetainedDatabases
		err = m.writeRecord(current)
	}
	m.mu.Unlock()
	if err != nil {
		return record{}, fmt.Errorf("bind fresh runtime database: %w", err)
	}
	return target, nil
}

func (m *Manager) importRuntimeUpgradeDatabase(ctx context.Context, target record, stage string) error {
	log, err := os.OpenFile(filepath.Join(m.root, target.Slug, "runtime-upgrade.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	dump, err := os.Open(filepath.Join(stage, "database.sql"))
	if err != nil {
		return errors.Join(err, log.Close())
	}
	script := `export MYSQL_PWD="$MARIADB_PASSWORD"; exec mariadb --binary-mode --skip-ssl --host=127.0.0.1 --user="$MARIADB_USER" -- "$MARIADB_DATABASE"`
	err = m.restoreCommandContext(ctx, target, []string{"exec", "-T", databaseService, "sh", "-c", script}, dump, log)
	if err := errors.Join(err, dump.Close(), log.Close()); err != nil {
		return fmt.Errorf("import runtime safety backup: %w", err)
	}
	return nil
}

func (m *Manager) startUpgradedRuntime(ctx context.Context, target record, j *runtimeUpgradeJournal) error {
	if err := m.runtimeUpgradePhase(ctx, j, "starting site"); err != nil {
		return err
	}
	if err := m.runLifecycleContext(ctx, target, []string{"up", "-d", "--build"}); err != nil {
		return err
	}
	if err := m.checkReady(ctx, target); err != nil {
		return err
	}
	m.mu.Lock()
	current, err := m.lifecycleRecord(target.Slug)
	if err == nil && current.RuntimeUpgradeID != j.OperationID {
		err = errors.New("runtime upgrade reservation changed")
	}
	if err == nil && current.SSH.State == "enabled" {
		err = m.startSSHContext(ctx, current)
	} else if err == nil && current.SSH.State != "" && current.SSH.State != "disabled" {
		err = errors.New("SSH state is unsettled")
	}
	m.mu.Unlock()
	return errors.Join(err, ctx.Err())
}

func (m *Manager) runRuntimeUpgrade(ctx context.Context, rec record, j runtimeUpgradeJournal) {
	err := m.applyRuntimeUpgrade(ctx, rec, &j)
	m.finishRuntimeUpgrade(ctx, rec, j, err, "upgraded")
}

func (m *Manager) finishRuntimeUpgrade(ctx context.Context, rec record, j runtimeUpgradeJournal, err error, outcome string) {
	if err == nil {
		m.mu.Lock()
		m.emergency.mu.Lock()
		current, readErr := m.lifecycleRecord(rec.Slug)
		if readErr == nil && (ctx.Err() != nil || current.RuntimeUpgradeID != j.OperationID) {
			readErr = errors.New("runtime upgrade reservation changed")
		}
		if readErr == nil {
			j.State, j.Phase, j.Outcome, j.Error = "succeeded", "complete", outcome, nil
			readErr = m.writeRuntimeUpgrade(j)
		}
		if readErr == nil {
			current.Status, current.Operation, current.RuntimeUpgradeID, current.Error = "ready", "", "", ""
			readErr = m.writeRecord(current)
		}
		m.emergency.mu.Unlock()
		m.mu.Unlock()
		err = readErr
	}
	if err == nil {
		return
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	stopErr := m.stopProjectContainers(stopCtx, rec.Project)
	cancel()
	slog.Error("runtime upgrade failed", "site", rec.Slug, "operation", j.OperationID, "error", errors.Join(err, stopErr))
	message := "Runtime upgrade failed or was interrupted. The environment is fenced; inspect its safety backup and worker logs before recovery."
	if stopErr != nil {
		message = "Runtime upgrade failed and container stop was not confirmed. Inspect the worker and safety backup before recovery."
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current, readErr := m.emergencyRecord(rec.Slug)
	if readErr == nil {
		current.Status, current.Operation, current.RuntimeUpgradeID, current.Error = "failed", "runtime-upgrade", j.OperationID, message
		current.ConfirmedStopped = false
		readErr = m.writeRecord(current)
	}
	j.State, j.Phase, j.Error = "failed", "failed", &message
	if saveErr := errors.Join(readErr, m.writeRuntimeUpgrade(j)); saveErr != nil {
		slog.Error("cannot persist runtime upgrade failure", "site", rec.Slug, "operation", j.OperationID, "error", saveErr)
	}
}
