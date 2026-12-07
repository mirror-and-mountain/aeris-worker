package sites

import (
	"errors"
	"os"
	"sync"
	"testing"
)

func distributedFenceRequest() DistributedSyncFenceRequest {
	return DistributedSyncFenceRequest{
		OperationID: "12345678-1234-4234-8234-123456789abc", Role: "source",
		Source: "staging", Destination: "production",
		SourceSlug: "child-staging", DestinationSlug: "remote-production",
		Selection: EnvironmentSyncSelection{Theme: true},
	}
}

func TestDistributedSyncFenceExcludesGroupAndIsIdempotent(t *testing.T) {
	m, records := syncTestGroup(t, &nativeSyncRunner{}, "development")
	req := distributedFenceRequest()
	status, err := m.AcquireDistributedSyncFence(req.SourceSlug, req)
	if err != nil || status.State != "held" {
		t.Fatalf("acquire: %#v %v", status, err)
	}
	retry, err := m.AcquireDistributedSyncFence(req.SourceSlug, req)
	if err != nil || retry != status {
		t.Fatalf("retry: %#v %v", retry, err)
	}
	changed := req
	changed.Selection = EnvironmentSyncSelection{Plugins: true}
	if _, err := m.AcquireDistributedSyncFence(req.SourceSlug, changed); !errors.Is(err, ErrConflict) {
		t.Fatalf("different selection accepted: %v", err)
	}
	m.mu.Lock()
	err = m.syncConflictLocked(records["root-site"])
	m.mu.Unlock()
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("group mutation was not fenced: %v", err)
	}
	if _, err := m.EnvironmentSyncStatus("root-site", req.OperationID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("native sync exposed distributed fence: %v", err)
	}
	status, err = m.ReleaseDistributedSyncFence(req.SourceSlug, req, false)
	if err != nil || status.State != "released" {
		t.Fatalf("release: %#v %v", status, err)
	}
	retry, err = m.AcquireDistributedSyncFence(req.SourceSlug, req)
	if err != nil || retry.State != "released" {
		t.Fatalf("released operation restarted: %#v %v", retry, err)
	}
}

func TestDistributedSyncFenceSurvivesRestartAndNeedsInspection(t *testing.T) {
	m, records := syncTestGroup(t, &nativeSyncRunner{}, "development")
	req := distributedFenceRequest()
	if _, err := m.AcquireDistributedSyncFence(req.SourceSlug, req); err != nil {
		t.Fatal(err)
	}
	m.syncRuns = make(map[string]*portalSyncRun)
	if err := m.recoverPortalSyncs(); err != nil {
		t.Fatal(err)
	}
	status, err := m.AcquireDistributedSyncFence(req.SourceSlug, req)
	if err != nil || status.State != "inspection_required" {
		t.Fatalf("recovered fence: %#v %v", status, err)
	}
	m.mu.Lock()
	err = m.syncConflictLocked(records["root-site"])
	m.mu.Unlock()
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("recovered group was not fenced: %v", err)
	}
	if _, err := m.ReleaseDistributedSyncFence(req.SourceSlug, req, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("uninspected release: %v", err)
	}
	status, err = m.ReleaseDistributedSyncFence(req.SourceSlug, req, true)
	if err != nil || status.State != "released" {
		t.Fatalf("inspected release: %#v %v", status, err)
	}
}

func TestDistributedSyncFenceTombstoneAndConcurrentAdmissions(t *testing.T) {
	m, _ := syncTestGroup(t, &nativeSyncRunner{}, "development")
	canceled := distributedFenceRequest()
	status, err := m.CancelDistributedSync(canceled.SourceSlug, canceled)
	if err != nil || status.State != "released" {
		t.Fatalf("cancel before start: %#v %v", status, err)
	}
	status, err = m.AcquireDistributedSyncFence(canceled.SourceSlug, canceled)
	if err != nil || status.State != "released" {
		t.Fatalf("canceled operation started: %#v %v", status, err)
	}
	status, err = m.CancelDistributedSync(canceled.SourceSlug, canceled)
	if err != nil || status.State != "released" {
		t.Fatalf("cancel retry did not retain tombstone: %#v %v", status, err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, id := range []string{"22345678-1234-4234-8234-123456789abc", "32345678-1234-4234-8234-123456789abc"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			req := distributedFenceRequest()
			req.OperationID = id
			_, err := m.AcquireDistributedSyncFence(req.SourceSlug, req)
			errs <- err
		}(id)
	}
	wg.Wait()
	close(errs)
	succeeded, conflicts := 0, 0
	for err := range errs {
		if err == nil {
			succeeded++
		} else if errors.Is(err, ErrConflict) {
			conflicts++
		} else {
			t.Fatalf("unexpected admission error: %v", err)
		}
	}
	if succeeded != 1 || conflicts != 1 {
		t.Fatalf("admissions: %d successes, %d conflicts", succeeded, conflicts)
	}
}

func TestDistributedSyncFenceDoesNotReportUnconfirmedRelease(t *testing.T) {
	m, records := syncTestGroup(t, &nativeSyncRunner{}, "development")
	req := distributedFenceRequest()
	if _, err := m.AcquireDistributedSyncFence(req.SourceSlug, req); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	op := m.syncRuns[groupRoot(records[req.SourceSlug])].op
	op.State, op.Resolved, op.CancelRequested = "failed", true, true
	err := m.writeSyncOperation(op)
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AcquireDistributedSyncFence(req.SourceSlug, req); !errors.Is(err, ErrConflict) {
		t.Fatalf("unconfirmed release accepted on acquire: %v", err)
	}
	if _, err := m.CancelDistributedSync(req.SourceSlug, req); !errors.Is(err, ErrConflict) {
		t.Fatalf("unconfirmed release accepted on cancel: %v", err)
	}
	if _, err := m.ExportDistributedSync(req.SourceSlug, req); !errors.Is(err, ErrConflict) {
		t.Fatalf("unconfirmed release accepted on export: %v", err)
	}
	if status, err := m.ReleaseDistributedSyncFence(req.SourceSlug, req, false); err != nil || status.State != "released" {
		t.Fatalf("confirm release: %#v %v", status, err)
	}
}

func TestDistributedSyncCancelRejectsUnconfirmedSafetyBackupJournal(t *testing.T) {
	m, records := syncTestGroup(t, &nativeSyncRunner{}, "development")
	req := distributedFenceRequest()
	req.Role, req.DestinationSlug = "destination", "child-production"
	if _, err := m.AcquireDistributedSyncFence(req.DestinationSlug, req); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	run := m.syncRuns[groupRoot(records[req.DestinationSlug])]
	run.op.SafetyBackupID = "22345678-1234-4234-8234-123456789abc"
	run.op.State = "failed"
	m.mu.Unlock()
	if _, err := m.CancelDistributedSync(req.DestinationSlug, req); !errors.Is(err, ErrConflict) {
		t.Fatalf("cancel accepted an uncertain backup journal: %v", err)
	}
	if err := os.Remove(m.syncOperationPath(req.OperationID, ".json")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CancelDistributedSync(req.DestinationSlug, req); !errors.Is(err, ErrConflict) {
		t.Fatalf("cancel treated an uncertain backup as unstarted: %v", err)
	}
}

func TestDistributedSyncCancelReportsDurableSafetyBackupIdentity(t *testing.T) {
	m, records := syncTestGroup(t, &nativeSyncRunner{}, "development")
	req := distributedFenceRequest()
	req.Role, req.DestinationSlug = "destination", "child-production"
	if _, err := m.AcquireDistributedSyncFence(req.DestinationSlug, req); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	run := m.syncRuns[groupRoot(records[req.DestinationSlug])]
	run.op.SafetyBackupID = "22345678-1234-4234-8234-123456789abc"
	err := m.writeSyncOperation(run.op)
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	status, err := m.CancelDistributedSync(req.DestinationSlug, req)
	if err != nil || status.SafetyBackupID != "22345678-1234-4234-8234-123456789abc" || !status.SafetyBackupMissing {
		t.Fatalf("cancel receipt did not identify safety backup: %#v %v", status, err)
	}
	m.mu.Lock()
	err = m.writeBackup(BackupStatus{OperationID: status.SafetyBackupID, SiteSlug: req.DestinationSlug, State: "running", Phase: "snapshot"})
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	status, err = m.CancelDistributedSync(req.DestinationSlug, req)
	if err != nil || status.SafetyBackupMissing {
		t.Fatalf("existing backup was reported missing: %#v %v", status, err)
	}
}

func TestDistributedSyncInterruptedImportFencesDestinationOnRestart(t *testing.T) {
	m, records := syncTestGroup(t, &nativeSyncRunner{}, "development")
	req := distributedFenceRequest()
	req.Role, req.DestinationSlug = "destination", "child-production"
	if _, err := m.AcquireDistributedSyncFence(req.DestinationSlug, req); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	op := m.syncRuns[groupRoot(records[req.DestinationSlug])].op
	op.Phase, op.Mutated = "copying files", true
	err := m.writeSyncOperation(op)
	m.syncRuns = make(map[string]*portalSyncRun)
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := m.recoverPortalSyncs(); err != nil {
		t.Fatal(err)
	}
	rec, err := m.lifecycleRecord(req.DestinationSlug)
	if err != nil || rec.Status != "failed" {
		t.Fatalf("interrupted destination not failed: %#v %v", rec, err)
	}
	status, err := m.AcquireDistributedSyncFence(req.DestinationSlug, req)
	if err != nil || status.State != "inspection_required" {
		t.Fatalf("interrupted fence: %#v %v", status, err)
	}
	if _, err := m.ReleaseDistributedSyncFence(req.DestinationSlug, req, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("interrupted destination released without inspection: %v", err)
	}
}
