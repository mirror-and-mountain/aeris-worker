package sites

import (
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/mirror-and-mountain/aeris-worker/internal/apps"
)

type DistributedSyncFenceRequest struct {
	OperationID     string                   `json:"operation_id"`
	Role            string                   `json:"role"`
	Source          string                   `json:"source"`
	Destination     string                   `json:"destination"`
	SourceSlug      string                   `json:"source_slug"`
	DestinationSlug string                   `json:"destination_slug"`
	Selection       EnvironmentSyncSelection `json:"selection"`
}

type DistributedSyncFenceStatus struct {
	OperationID         string `json:"operation_id"`
	State               string `json:"state"`
	SafetyBackupID      string `json:"safety_backup_id"`
	SafetyBackupMissing bool   `json:"safety_backup_missing"`
}

func validateDistributedFence(slug string, req DistributedSyncFenceRequest) error {
	if !operationIDPattern.MatchString(req.OperationID) || !slugPattern.MatchString(slug) ||
		!slugPattern.MatchString(req.SourceSlug) || !slugPattern.MatchString(req.DestinationSlug) ||
		!validEnvironment(req.Source) || !validEnvironment(req.Destination) || req.Source == req.Destination ||
		(req.Role != "source" && req.Role != "destination") ||
		(req.Role == "source" && slug != req.SourceSlug) ||
		(req.Role == "destination" && slug != req.DestinationSlug) {
		return ErrInvalid
	}
	return validateSyncSelection(req.Selection)
}

func distributedFenceStatus(op portalSyncOperation) DistributedSyncFenceStatus {
	state := "held"
	if op.Resolved {
		state = "released"
	} else if op.State == "failed" {
		state = "inspection_required"
	}
	return DistributedSyncFenceStatus{
		OperationID: op.OperationID, State: state, SafetyBackupID: op.SafetyBackupID,
		SafetyBackupMissing: op.Role == "destination" && op.SafetyBackupID == "",
	}
}

// AcquireDistributedSyncFence durably excludes local group mutations until release.
func (m *Manager) AcquireDistributedSyncFence(slug string, req DistributedSyncFenceRequest) (DistributedSyncFenceStatus, error) {
	if err := validateDistributedFence(slug, req); err != nil {
		return DistributedSyncFenceStatus{}, err
	}
	req.OperationID = strings.ToLower(req.OperationID)
	operation, err := m.emergency.begin(m.ctx, slug)
	if err != nil {
		return DistributedSyncFenceStatus{}, err
	}
	defer m.emergency.finish(operation)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := operation.ctx.Err(); err != nil {
		return DistributedSyncFenceStatus{}, err
	}
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return DistributedSyncFenceStatus{}, err
	}
	if err := requireCapability(rec.Application, apps.PortalSync); err != nil {
		return DistributedSyncFenceStatus{}, err
	}
	root := groupRoot(rec)
	if err := m.emergency.attach(operation, root); err != nil {
		return DistributedSyncFenceStatus{}, err
	}
	prior, err := m.readSyncOperation(req.OperationID)
	if err == nil {
		if prior.Mode != "distributed" || prior.Role != req.Role || prior.Root != root ||
			prior.Source != req.Source || prior.Destination != req.Destination ||
			(!prior.CanceledBeforeStart && (prior.SourceSlug != req.SourceSlug ||
				prior.DestinationSlug != req.DestinationSlug || !reflect.DeepEqual(prior.Selection, req.Selection))) {
			return DistributedSyncFenceStatus{}, fmt.Errorf("%w: operation ID already belongs to another synchronization", ErrConflict)
		}
		run := m.syncRuns[root]
		if prior.Resolved {
			if run != nil && run.op.OperationID == prior.OperationID {
				return DistributedSyncFenceStatus{}, fmt.Errorf("%w: synchronization release is not confirmed", ErrConflict)
			}
		} else {
			if run == nil || run.op.OperationID != prior.OperationID ||
				(run.op.State == "failed" && prior.State != "failed") {
				return DistributedSyncFenceStatus{}, fmt.Errorf("%w: synchronization outcome is not confirmed", ErrConflict)
			}
		}
		return distributedFenceStatus(prior), nil
	}
	if !errors.Is(err, ErrNotFound) {
		return DistributedSyncFenceStatus{}, err
	}
	if err := m.syncConflictLocked(rec); err != nil {
		return DistributedSyncFenceStatus{}, err
	}
	rootRecord, err := m.lifecycleRecord(root)
	if err != nil || rootRecord.SourceSiteSlug != "" {
		return DistributedSyncFenceStatus{}, fmt.Errorf("%w: local site group is not confirmed", ErrConflict)
	}
	members, err := m.environmentMembersLocked(rootRecord)
	if err != nil {
		return DistributedSyncFenceStatus{}, err
	}
	name := rec.Environment
	if name == "" {
		name = "development"
	}
	expected := req.Source
	if req.Role == "destination" {
		expected = req.Destination
	}
	if member, exists := members[name]; !exists || member.Slug != rec.Slug || name != expected || rec.Status != "ready" ||
		(rec.SSH.State != "" && rec.SSH.State != "disabled" && rec.SSH.State != "enabled") {
		return DistributedSyncFenceStatus{}, fmt.Errorf("%w: selected environment is not ready", ErrConflict)
	}
	for _, member := range members {
		if member.Status != "ready" && member.Status != "stopped" && member.Status != "removed" && member.Status != "failed" {
			return DistributedSyncFenceStatus{}, fmt.Errorf("%w: another group operation is not settled", ErrConflict)
		}
	}
	if err := m.assertReservationsWithinBudget(); err != nil {
		return DistributedSyncFenceStatus{}, err
	}
	op := portalSyncOperation{
		EnvironmentSyncStatus: EnvironmentSyncStatus{OperationID: req.OperationID, State: "running"},
		Mode:                  "distributed", Role: req.Role, Root: root, Source: req.Source, Destination: req.Destination,
		SourceSlug: req.SourceSlug, DestinationSlug: req.DestinationSlug, Selection: req.Selection, Phase: "fenced",
	}
	run := &portalSyncRun{op: op}
	m.syncRuns[root] = run
	if err := m.writeSyncOperation(op); err != nil {
		run.op.State = "failed"
		return DistributedSyncFenceStatus{}, err
	}
	return distributedFenceStatus(op), nil
}

// ReleaseDistributedSyncFence records a cancellation tombstone or releases an inspected fence.
func (m *Manager) ReleaseDistributedSyncFence(slug string, req DistributedSyncFenceRequest, inspected bool) (DistributedSyncFenceStatus, error) {
	if err := validateDistributedFence(slug, req); err != nil {
		return DistributedSyncFenceStatus{}, err
	}
	req.OperationID = strings.ToLower(req.OperationID)
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return DistributedSyncFenceStatus{}, err
	}
	root := groupRoot(rec)
	op, err := m.readSyncOperation(req.OperationID)
	if errors.Is(err, ErrNotFound) {
		if run := m.syncRuns[root]; run != nil && run.op.OperationID == req.OperationID {
			if run.op.Mode != "distributed" || run.op.Role != req.Role || run.op.Source != req.Source ||
				run.op.Destination != req.Destination || run.op.SourceSlug != req.SourceSlug ||
				run.op.DestinationSlug != req.DestinationSlug || !reflect.DeepEqual(run.op.Selection, req.Selection) ||
				run.op.SafetyBackupID != "" || run.cancel != nil || run.transfers != 0 {
				return DistributedSyncFenceStatus{}, fmt.Errorf("%w: synchronization activity is not settled", ErrConflict)
			}
		}
		message := "Synchronization was canceled before it started."
		op = portalSyncOperation{
			EnvironmentSyncStatus: EnvironmentSyncStatus{OperationID: req.OperationID, State: "failed", Error: &message},
			Mode:                  "distributed", Role: req.Role, Root: root, Source: req.Source, Destination: req.Destination,
			CancelRequested: true, CanceledBeforeStart: true, Resolved: true,
		}
		if err := m.writeSyncOperation(op); err != nil {
			return DistributedSyncFenceStatus{}, err
		}
		if run := m.syncRuns[root]; run != nil && run.op.OperationID == req.OperationID && run.cancel == nil && run.transfers == 0 {
			delete(m.syncRuns, root)
		}
		return distributedFenceStatus(op), nil
	}
	if err != nil {
		return DistributedSyncFenceStatus{}, err
	}
	if op.Mode != "distributed" || op.Role != req.Role || op.Root != root ||
		op.Source != req.Source || op.Destination != req.Destination ||
		(!op.CanceledBeforeStart && (op.SourceSlug != req.SourceSlug ||
			op.DestinationSlug != req.DestinationSlug || !reflect.DeepEqual(op.Selection, req.Selection))) {
		return DistributedSyncFenceStatus{}, fmt.Errorf("%w: operation ID belongs to another synchronization", ErrConflict)
	}
	if op.Resolved {
		if run := m.syncRuns[root]; run != nil && run.op.OperationID == req.OperationID {
			if run.cancel != nil || run.transfers != 0 {
				return DistributedSyncFenceStatus{}, fmt.Errorf("%w: synchronization activity is not settled", ErrConflict)
			}
			if err := m.writeSyncOperation(op); err != nil {
				return DistributedSyncFenceStatus{}, err
			}
			delete(m.syncRuns, root)
		}
		return distributedFenceStatus(op), nil
	}
	if (op.State == "failed" || (op.Mutated && op.State != "succeeded")) && !inspected {
		return DistributedSyncFenceStatus{}, fmt.Errorf("%w: inspect the synchronization before release", ErrConflict)
	}
	if run := m.syncRuns[root]; run == nil || run.op.OperationID != req.OperationID || run.cancel != nil || run.transfers != 0 ||
		(run.op.State == "failed" && op.State != "failed") {
		return DistributedSyncFenceStatus{}, fmt.Errorf("%w: synchronization activity is not settled", ErrConflict)
	}
	if op.SafetyBackupID != "" && !inspected {
		backup, err := m.readBackup(slug, op.SafetyBackupID)
		if err != nil || backup.State != "succeeded" {
			return DistributedSyncFenceStatus{}, fmt.Errorf("%w: inspect the destination safety backup before release", ErrConflict)
		}
	}
	if err := errors.Join(removeSyncFile(m.syncOperationPath(req.OperationID, ".bundle")),
		removeSyncFile(m.syncOperationPath(req.OperationID, ".incoming"))); err != nil {
		return DistributedSyncFenceStatus{}, err
	}
	if op.State != "succeeded" {
		op.State, op.CancelRequested = "failed", true
	}
	op.Resolved = true
	if err := m.writeSyncOperation(op); err != nil {
		return DistributedSyncFenceStatus{}, err
	}
	delete(m.syncRuns, root)
	return distributedFenceStatus(op), nil
}

// CancelDistributedSync requests cancellation without releasing the group fence.
func (m *Manager) CancelDistributedSync(slug string, req DistributedSyncFenceRequest) (DistributedSyncFenceStatus, error) {
	if err := validateDistributedFence(slug, req); err != nil {
		return DistributedSyncFenceStatus{}, err
	}
	req.OperationID = strings.ToLower(req.OperationID)
	m.mu.Lock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		m.mu.Unlock()
		return DistributedSyncFenceStatus{}, err
	}
	root := groupRoot(rec)
	op, err := m.readSyncOperation(req.OperationID)
	if errors.Is(err, ErrNotFound) {
		m.mu.Unlock()
		return m.ReleaseDistributedSyncFence(slug, req, false)
	}
	defer m.mu.Unlock()
	if err != nil {
		return DistributedSyncFenceStatus{}, err
	}
	if !matchesDistributedFence(op, root, req) && !(op.CanceledBeforeStart && op.Mode == "distributed" &&
		op.Role == req.Role && op.Root == root && op.Source == req.Source && op.Destination == req.Destination) {
		return DistributedSyncFenceStatus{}, ErrConflict
	}
	if op.Resolved {
		if run := m.syncRuns[root]; run != nil && run.op.OperationID == op.OperationID {
			return DistributedSyncFenceStatus{}, fmt.Errorf("%w: synchronization release is not confirmed", ErrConflict)
		}
		return m.distributedCancellationStatus(slug, op, nil)
	}
	run := m.syncRuns[root]
	if run == nil || run.op.OperationID != req.OperationID ||
		(run.op.State == "failed" && op.State != "failed") || run.op.SafetyBackupID != op.SafetyBackupID {
		return DistributedSyncFenceStatus{}, fmt.Errorf("%w: synchronization fence is not confirmed", ErrConflict)
	}
	run.op.CancelRequested = true
	op.CancelRequested = true
	err = m.writeSyncOperation(op)
	if run.cancel != nil {
		run.cancel()
	}
	if err != nil {
		return DistributedSyncFenceStatus{}, err
	}
	return m.distributedCancellationStatus(slug, op, run)
}

func (m *Manager) distributedCancellationStatus(slug string, op portalSyncOperation, run *portalSyncRun) (DistributedSyncFenceStatus, error) {
	status := distributedFenceStatus(op)
	if op.Role == "destination" && op.SafetyBackupID != "" && op.Phase == "fenced" && !op.Mutated && (run == nil || run.transfers == 0) {
		if _, err := m.readBackup(slug, op.SafetyBackupID); errors.Is(err, ErrNotFound) {
			status.SafetyBackupMissing = true
		} else if err != nil {
			return DistributedSyncFenceStatus{}, err
		}
	}
	return status, nil
}
