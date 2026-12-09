package sites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/mirror-and-mountain/aeris-worker/internal/runtimerelease"
)

// RuntimeUpgradeStatus reports the durable status of a runtime upgrade.
type RuntimeUpgradeStatus struct {
	OperationID string  `json:"operation_id"`
	SiteSlug    string  `json:"site_slug"`
	State       string  `json:"state"`
	Phase       string  `json:"phase"`
	Reference   string  `json:"reference"`
	Version     string  `json:"version"`
	BackupID    string  `json:"backup_id"`
	RecoveryID  string  `json:"recovery_id,omitempty"`
	Outcome     string  `json:"outcome,omitempty"`
	Error       *string `json:"error"`
}

type runtimeUpgradeJournal struct {
	RuntimeUpgradeStatus
	PreviousRuntime   runtimeBinding          `json:"previous_runtime"`
	PreviousDatabase  string                  `json:"previous_database,omitempty"`
	Target            runtimerelease.Snapshot `json:"target"`
	DatabaseDirectory string                  `json:"database_directory"`
	RecoveryDirectory string                  `json:"recovery_directory,omitempty"`
}

func (m *Manager) runtimeUpgradeDir(slug string) string {
	return filepath.Join(m.root, slug, "runtime-upgrades")
}

func (m *Manager) ensureRuntimeUpgradeDir(slug string) error {
	dir := m.runtimeUpgradeDir(slug)
	if err := os.Mkdir(dir, 0700); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return err
		}
	} else {
		parent, err := os.Open(filepath.Dir(dir))
		if err != nil {
			return err
		}
		if err := errors.Join(parent.Sync(), parent.Close()); err != nil {
			return err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return errors.New("runtime upgrade journal directory must be private")
	}
	return nil
}

func (m *Manager) readRuntimeUpgrade(slug, id string) (runtimeUpgradeJournal, error) {
	var journal runtimeUpgradeJournal
	if !slugPattern.MatchString(slug) || !operationIDPattern.MatchString(id) {
		return journal, ErrInvalid
	}
	id = strings.ToLower(id)
	if err := m.ensureRuntimeUpgradeDir(slug); err != nil {
		return journal, err
	}
	filename := filepath.Join(m.runtimeUpgradeDir(slug), id+".json")
	info, err := os.Lstat(filename)
	if errors.Is(err, os.ErrNotExist) {
		return journal, ErrNotFound
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 128<<10 {
		return journal, errors.New("runtime upgrade journal is missing or unsafe")
	}
	data, err := os.ReadFile(filename)
	if err != nil || json.Unmarshal(data, &journal) != nil || journal.SiteSlug != slug || journal.OperationID != id ||
		journal.BackupID != id || journal.Reference != journal.Target.Reference ||
		journal.Version != journal.Target.Manifest.Version ||
		journal.DatabaseDirectory != "database-runtime-"+strings.ReplaceAll(id, "-", "") {
		return runtimeUpgradeJournal{}, errors.New("runtime upgrade journal is invalid")
	}
	if (journal.RecoveryID != "" && (!operationIDPattern.MatchString(journal.RecoveryID) ||
		journal.RecoveryID != strings.ToLower(journal.RecoveryID) ||
		journal.RecoveryDirectory != "database-runtime-"+strings.ReplaceAll(journal.RecoveryID, "-", ""))) ||
		(journal.RecoveryID == "" && journal.RecoveryDirectory != "") {
		return runtimeUpgradeJournal{}, errors.New("runtime recovery journal is invalid")
	}
	switch journal.State {
	case "queued", "running", "succeeded", "failed":
	default:
		return runtimeUpgradeJournal{}, errors.New("runtime upgrade journal has an invalid state")
	}
	return journal, nil
}

func (m *Manager) writeRuntimeUpgrade(j runtimeUpgradeJournal) error {
	if err := m.ensureRuntimeUpgradeDir(j.SiteSlug); err != nil {
		return err
	}
	return writePrivateJSON(m.runtimeUpgradeDir(j.SiteSlug), j.OperationID+".json", j)
}

func (m *Manager) assertRuntimeUpgradeNotCancelled(slug, id string) error {
	if err := m.ensureRuntimeUpgradeDir(slug); err != nil {
		return err
	}
	_, err := os.Lstat(filepath.Join(m.runtimeUpgradeDir(slug), id+".cancelled"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: this runtime operation was cancelled during emergency inspection", ErrConflict)
}

func (m *Manager) cancelUnacceptedRuntimeUpgrade(slug, id string, rec *record) error {
	if !operationIDPattern.MatchString(id) || id != strings.ToLower(id) {
		return ErrInvalid
	}
	if rec == nil || rec.RuntimeUpgradeID != "" {
		return fmt.Errorf("%w: runtime ownership requires inspection", ErrConflict)
	}
	if _, err := m.readRuntimeUpgrade(slug, id); !errors.Is(err, ErrNotFound) {
		return errors.Join(fmt.Errorf("%w: an accepted runtime operation cannot be cancelled", ErrConflict), err)
	}
	if _, err := m.readBackup(slug, id); !errors.Is(err, ErrNotFound) {
		return errors.Join(fmt.Errorf("%w: a runtime safety backup requires inspection", ErrConflict), err)
	}
	return writePrivateJSON(m.runtimeUpgradeDir(slug), id+".cancelled", map[string]string{"operation_id": id})
}

func databaseSeriesAtLeast(source, target string) bool {
	parse := func(value string) ([2]uint64, bool) {
		var series [2]uint64
		parts := strings.Split(value, ".")
		if len(parts) != 2 {
			return series, false
		}
		for i, part := range parts {
			n, err := strconv.ParseUint(part, 10, 32)
			if err != nil || strconv.FormatUint(n, 10) != part {
				return series, false
			}
			series[i] = n
		}
		return series, series[0] != 0
	}
	from, fromOK := parse(source)
	to, toOK := parse(target)
	return fromOK && toOK && (to[0] > from[0] || (to[0] == from[0] && to[1] >= from[1]))
}

// RuntimeUpgradeSupported reports whether the engine can inspect and import runtimes.
func (m *Manager) RuntimeUpgradeSupported() bool {
	if m == nil {
		return false
	}
	_, inspect := m.runner.(splitRunner)
	_, importSQL := m.runner.(inputRunner)
	return inspect && importSQL
}

// RuntimeUpgrade returns an existing runtime migration's durable status.
func (m *Manager) RuntimeUpgrade(slug, id string) (RuntimeUpgradeStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.emergencyRecord(slug)
	if err != nil {
		return RuntimeUpgradeStatus{}, err
	}
	j, err := m.readRuntimeUpgrade(slug, id)
	if err == nil && j.State == "succeeded" && rec.RuntimeUpgradeID == j.OperationID {
		j.State, j.Phase = "running", "confirming"
	}
	return j.RuntimeUpgradeStatus, err
}

// StartRuntimeUpgrade reserves an immutable target and starts a fenced migration.
func (m *Manager) StartRuntimeUpgrade(ctx context.Context, slug, id, reference, version string) (RuntimeUpgradeStatus, error) {
	id = strings.ToLower(id)
	if !slugPattern.MatchString(slug) || !operationIDPattern.MatchString(id) {
		return RuntimeUpgradeStatus{}, ErrInvalid
	}
	m.mu.Lock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		m.mu.Unlock()
		return RuntimeUpgradeStatus{}, err
	}
	if err := m.assertRuntimeUpgradeNotCancelled(slug, id); err != nil {
		m.mu.Unlock()
		return RuntimeUpgradeStatus{}, err
	}
	existing, err := m.readRuntimeUpgrade(slug, id)
	if err == nil {
		m.mu.Unlock()
		if existing.Reference != reference || existing.Version != version {
			return RuntimeUpgradeStatus{}, fmt.Errorf("%w: runtime upgrade ID already belongs to another release", ErrConflict)
		}
		if existing.State == "succeeded" && rec.RuntimeUpgradeID == existing.OperationID {
			existing.State, existing.Phase = "running", "confirming"
		}
		return existing.RuntimeUpgradeStatus, nil
	}
	m.mu.Unlock()
	if !errors.Is(err, ErrNotFound) {
		return RuntimeUpgradeStatus{}, err
	}
	runner, ok := m.runner.(splitRunner)
	if !ok {
		return RuntimeUpgradeStatus{}, errors.New("container engine cannot inspect runtime releases")
	}
	if _, ok := m.runner.(inputRunner); !ok {
		return RuntimeUpgradeStatus{}, errors.New("container engine cannot import a database")
	}
	bundle, err := runtimerelease.Fetch(ctx, runner, m.engine, reference, version, m.environment(record{}, Request{}))
	if errors.Is(err, runtimerelease.ErrInvalidRelease) {
		return RuntimeUpgradeStatus{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if err != nil {
		return RuntimeUpgradeStatus{}, err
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
	if err := errors.Join(ctx.Err(), operation.ctx.Err()); err != nil {
		return RuntimeUpgradeStatus{}, err
	}
	if existing, err := m.readRuntimeUpgrade(slug, id); err == nil {
		if existing.Reference != reference || existing.Version != version {
			return RuntimeUpgradeStatus{}, ErrConflict
		}
		return existing.RuntimeUpgradeStatus, nil
	} else if !errors.Is(err, ErrNotFound) {
		return RuntimeUpgradeStatus{}, err
	}
	rec, err = m.lifecycleRecord(slug)
	if err != nil {
		return RuntimeUpgradeStatus{}, err
	}
	if err := m.assertRuntimeUpgradeNotCancelled(slug, id); err != nil {
		return RuntimeUpgradeStatus{}, err
	}
	if err := m.syncConflictLocked(rec); err != nil {
		return RuntimeUpgradeStatus{}, err
	}
	if rec.Status != "ready" || rec.Demo != nil || rec.Runtime == nil ||
		(rec.SSH.State != "" && rec.SSH.State != "disabled" && rec.SSH.State != "enabled") {
		return RuntimeUpgradeStatus{}, fmt.Errorf("%w: a ready, pinned environment with settled SSH is required", ErrConflict)
	}
	if rec.Runtime.Release.Reference == reference {
		return RuntimeUpgradeStatus{}, fmt.Errorf("%w: the environment already uses this runtime", ErrConflict)
	}
	if !databaseSeriesAtLeast(rec.Runtime.Release.Manifest.MariaDBSeries, bundle.Manifest.MariaDBSeries) {
		return RuntimeUpgradeStatus{}, fmt.Errorf("%w: MariaDB downgrades or invalid series are not supported", ErrInvalid)
	}
	if err := m.assertReservationsWithinBudget(); err != nil {
		return RuntimeUpgradeStatus{}, err
	}
	if _, err := m.readBackup(slug, id); err == nil {
		return RuntimeUpgradeStatus{}, fmt.Errorf("%w: runtime safety backup ID is already in use", ErrConflict)
	} else if !errors.Is(err, ErrNotFound) {
		return RuntimeUpgradeStatus{}, err
	}
	snapshot, err := runtimerelease.Retain(m.root, reference, bundle)
	if err != nil {
		return RuntimeUpgradeStatus{}, err
	}
	if _, err := runtimerelease.VerifyForUse(m.root, snapshot); err != nil {
		return RuntimeUpgradeStatus{}, err
	}
	journal := runtimeUpgradeJournal{
		RuntimeUpgradeStatus: RuntimeUpgradeStatus{OperationID: id, SiteSlug: slug, State: "queued", Phase: "queued",
			Reference: reference, Version: version, BackupID: id},
		PreviousRuntime: *rec.Runtime, PreviousDatabase: rec.DatabaseDirectory, Target: snapshot,
		DatabaseDirectory: "database-runtime-" + strings.ReplaceAll(id, "-", ""),
	}
	if err := m.writeRuntimeUpgrade(journal); err != nil {
		return RuntimeUpgradeStatus{}, err
	}
	rec.Status, rec.Operation, rec.RuntimeUpgradeID, rec.Error = "operating", "runtime-upgrade", id, ""
	rec.ConfirmedStopped = false
	if err := m.writeRecord(rec); err != nil {
		message := "Runtime reservation could not be confirmed; inspect the environment before recovery."
		journal.State, journal.Phase, journal.Error = "failed", "failed", &message
		return RuntimeUpgradeStatus{}, errors.Join(err, m.writeRuntimeUpgrade(journal))
	}
	m.jobs.Add(1)
	transferred = true
	go func() {
		defer m.jobs.Done()
		defer m.emergency.finish(operation)
		m.runRuntimeUpgrade(operation.ctx, rec, journal)
	}()
	return journal.RuntimeUpgradeStatus, nil
}
