package sites

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/mirror-and-mountain/aeris-worker/internal/runtimerelease"
)

func (m *Manager) runtimeRecoveryRecord(slug string) (record, error) {
	rec, err := m.emergencyRecord(slug)
	if err != nil {
		return record{}, err
	}
	if !operationIDPattern.MatchString(rec.RuntimeUpgradeID) ||
		rec.RuntimeUpgradeID != strings.ToLower(rec.RuntimeUpgradeID) ||
		rec.Operation != "runtime-upgrade" || (rec.Status != "failed" && rec.Status != "operating") {
		return record{}, errors.New("site does not have a fenced runtime recovery")
	}
	if err := m.validateDatabaseDirectories(rec); err != nil {
		return record{}, err
	}
	if _, err := m.readRuntimeUpgrade(slug, rec.RuntimeUpgradeID); err != nil {
		return record{}, err
	}
	return rec, nil
}

// RecoverRuntimeUpgrade restores a verified safety backup into a new database.
func (m *Manager) RecoverRuntimeUpgrade(slug, id, recoveryID string, confirmed bool) (RuntimeUpgradeStatus, error) {
	id, recoveryID = strings.ToLower(id), strings.ToLower(recoveryID)
	if !slugPattern.MatchString(slug) || !operationIDPattern.MatchString(id) || !operationIDPattern.MatchString(recoveryID) || !confirmed || id == recoveryID {
		return RuntimeUpgradeStatus{}, ErrInvalid
	}
	if _, ok := m.runner.(inputRunner); !ok {
		return RuntimeUpgradeStatus{}, errors.New("container engine cannot import a database")
	}
	operation, err := m.emergency.begin(m.ctx, slug)
	if err != nil {
		return RuntimeUpgradeStatus{}, err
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
		return RuntimeUpgradeStatus{}, err
	}
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		rec, err = m.runtimeRecoveryRecord(slug)
	}
	if err != nil {
		return RuntimeUpgradeStatus{}, err
	}
	j, err := m.readRuntimeUpgrade(slug, id)
	if err != nil {
		return RuntimeUpgradeStatus{}, err
	}
	if j.RecoveryID == recoveryID {
		return j.RuntimeUpgradeStatus, nil
	}
	if rec.RuntimeUpgradeID != id || rec.Status != "failed" || j.State != "failed" {
		return RuntimeUpgradeStatus{}, fmt.Errorf("%w: a failed, fenced runtime upgrade is required", ErrConflict)
	}
	if !validRuntimeID(j.PreviousRuntime.SiteUID) || !validRuntimeID(j.PreviousRuntime.SiteGID) {
		return RuntimeUpgradeStatus{}, errors.New("invalid recovery runtime ownership")
	}
	if _, err := runtimerelease.VerifyForUse(m.root, j.PreviousRuntime.Release); err != nil {
		return RuntimeUpgradeStatus{}, fmt.Errorf("verify recovery runtime: %w", err)
	}
	backup, err := m.readBackupWithRuntimeRecovery(slug, j.BackupID, true)
	if err != nil {
		return RuntimeUpgradeStatus{}, err
	}
	if backup.State != "succeeded" {
		return RuntimeUpgradeStatus{}, fmt.Errorf("%w: a completed safety backup is required", ErrConflict)
	}
	j.RecoveryID = recoveryID
	j.RecoveryDirectory = "database-runtime-" + strings.ReplaceAll(recoveryID, "-", "")
	j.State, j.Phase, j.Outcome, j.Error = "queued", "queued recovery", "", nil
	if err := m.writeRuntimeUpgrade(j); err != nil {
		return RuntimeUpgradeStatus{}, err
	}
	rec.Status, rec.Operation, rec.Error = "operating", "runtime-upgrade", ""
	if err := m.writeRecord(rec); err != nil {
		message := "Runtime recovery reservation could not be confirmed; inspect the environment."
		j.State, j.Phase, j.Error = "failed", "failed", &message
		return RuntimeUpgradeStatus{}, errors.Join(err, m.writeRuntimeUpgrade(j))
	}
	m.jobs.Add(1)
	transferred = true
	go func() {
		defer m.jobs.Done()
		defer m.emergency.finish(operation)
		err := m.applyRuntimeRecovery(operation.ctx, rec, &j, backup)
		m.finishRuntimeUpgrade(operation.ctx, rec, j, err, "recovered")
	}()
	return j.RuntimeUpgradeStatus, nil
}

func (m *Manager) applyRuntimeRecovery(ctx context.Context, rec record, j *runtimeUpgradeJournal, op BackupStatus) (result error) {
	if err := m.runtimeUpgradePhase(ctx, j, "verifying recovery backup"); err != nil {
		return err
	}
	source := rec
	source.Runtime = &j.PreviousRuntime
	source.DatabaseDirectory = j.PreviousDatabase
	stage, err := m.verifyRuntimeUpgradeBackup(ctx, source, op)
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(filepath.Dir(stage)); err != nil {
			result = errors.Join(result, fmt.Errorf("remove private runtime recovery staging directory: %w", err))
		}
	}()
	if err := m.runtimeUpgradePhase(ctx, j, "stopping environment for recovery"); err != nil {
		return err
	}
	if err := m.stopProjectContainers(ctx, rec.Project); err != nil {
		return err
	}
	if err := m.runtimeUpgradePhase(ctx, j, "preparing recovery database"); err != nil {
		return err
	}
	target, err := m.prepareRuntimeUpgradeDatabase(ctx, rec, j, &j.PreviousRuntime, j.RecoveryDirectory)
	if err != nil {
		return err
	}
	if err := m.runtimeUpgradePhase(ctx, j, "starting recovery database"); err != nil {
		return err
	}
	if err := m.runLifecycleContext(ctx, target, []string{"up", "-d", "--wait", "mariadb"}); err != nil {
		return err
	}
	if err := m.runtimeUpgradePhase(ctx, j, "importing recovery database"); err != nil {
		return err
	}
	if err := m.importRuntimeUpgradeDatabase(ctx, target, stage); err != nil {
		return err
	}
	if err := m.runtimeUpgradePhase(ctx, j, "restoring backup files"); err != nil {
		return err
	}
	files := filepath.Join(m.root, rec.Slug, "files")
	previous := filepath.Join(m.root, rec.Slug, "runtime-previous-"+j.RecoveryID)
	if _, err := os.Lstat(previous); err == nil {
		return errors.New("runtime recovery files already exist")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if info, err := os.Lstat(files); err == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("runtime recovery files directory is unsafe")
		}
		if err := os.Rename(files, previous); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if rec.Resources.DiskMB > 0 {
		if err := os.Mkdir(files, 0700); err != nil {
			return err
		}
		if m.quota == nil || rec.QuotaProjectID == 0 || rec.QuotaState != "active" {
			return errors.New("runtime recovery file quota is uncertain")
		}
		if err := m.quota.assignDirectory(rec.QuotaProjectID, files); err != nil {
			return fmt.Errorf("assign recovery files to disk quota: %w", err)
		}
		if err := copyRestoreFiles(ctx, filepath.Join(stage, "files"), files); err != nil {
			return err
		}
	} else if err := os.Rename(filepath.Join(stage, "files"), files); err != nil {
		return err
	}
	log, err := os.OpenFile(filepath.Join(m.root, rec.Slug, "runtime-upgrade.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	err = m.restoreCommandContext(ctx, target, m.siteFilesOwnershipArgs(target, "/var/www/html", true), nil, log)
	if err := errors.Join(err, log.Close()); err != nil {
		return fmt.Errorf("restore site file ownership: %w", err)
	}
	return m.startUpgradedRuntime(ctx, target, j)
}
