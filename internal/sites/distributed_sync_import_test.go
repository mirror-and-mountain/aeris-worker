package sites

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type otherPrefixRunner struct{ nativeSyncRunner }

func (r *otherPrefixRunner) Run(ctx context.Context, engine string, args, env []string, output io.Writer) error {
	if contains(args, "config") && contains(args, "table_prefix") {
		_, err := io.WriteString(output, "other_\n")
		return err
	}
	return r.nativeSyncRunner.Run(ctx, engine, args, env, output)
}

func prepareDistributedSafetyBackup(t *testing.T, m *Manager, req DistributedSyncFenceRequest) {
	t.Helper()
	id := "52345678-1234-4234-8234-123456789abc"
	if _, err := m.StartDistributedSyncSafetyBackup(req.DestinationSlug, id, req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	status, err := m.BackupStatus(req.DestinationSlug, id)
	if err != nil || status.State != "succeeded" {
		t.Fatalf("safety backup: %#v %v", status, err)
	}
}

func TestDistributedSyncUploadRequiresVerifiedReceipt(t *testing.T) {
	m, _ := syncTestGroup(t, &nativeSyncRunner{}, "development")
	req := distributedFenceRequest()
	req.Role, req.DestinationSlug = "destination", "child-production"
	if _, err := m.AcquireDistributedSyncFence(req.DestinationSlug, req); err != nil {
		t.Fatal(err)
	}
	prepareDistributedSafetyBackup(t, m, req)
	data := []byte("selective sync bundle")
	hash := sha256.Sum256(data)
	digest := hex.EncodeToString(hash[:])
	status, err := m.UploadDistributedSyncBundle(req.DestinationSlug, req, int64(len(data)), digest, bytes.NewReader(data))
	if err != nil || status.Phase != "received" || status.Size != int64(len(data)) || status.SHA256 != digest {
		t.Fatalf("upload: %#v %v", status, err)
	}
	if _, err := m.UploadDistributedSyncBundle(req.DestinationSlug, req, int64(len(data)), digest, bytes.NewReader(nil)); err != nil {
		t.Fatalf("idempotent receipt: %v", err)
	}
	if _, err := m.UploadDistributedSyncBundle(req.DestinationSlug, req, int64(len(data))+1, digest, bytes.NewReader(data)); !errors.Is(err, ErrConflict) {
		t.Fatalf("different receipt accepted: %v", err)
	}
	saved, err := os.ReadFile(m.syncOperationPath(req.OperationID, ".bundle"))
	if err != nil || !bytes.Equal(saved, data) {
		t.Fatalf("stored bundle: %q %v", saved, err)
	}
	if _, err := m.ReleaseDistributedSyncFence(req.DestinationSlug, req, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.syncOperationPath(req.OperationID, ".bundle")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle not removed: %v", err)
	}
}

func TestDistributedSyncUploadFailureRetainsFence(t *testing.T) {
	for _, data := range [][]byte{[]byte("short"), []byte("tampered bytes"), []byte("too many bytes!!")} {
		t.Run(string(data), func(t *testing.T) {
			m, _ := syncTestGroup(t, &nativeSyncRunner{}, "development")
			req := distributedFenceRequest()
			req.Role, req.DestinationSlug = "destination", "child-production"
			if _, err := m.AcquireDistributedSyncFence(req.DestinationSlug, req); err != nil {
				t.Fatal(err)
			}
			prepareDistributedSafetyBackup(t, m, req)

			expected := []byte("approved bytes")
			hash := sha256.Sum256(expected)
			if _, err := m.UploadDistributedSyncBundle(req.DestinationSlug, req, int64(len(expected)), hex.EncodeToString(hash[:]), bytes.NewReader(data)); !errors.Is(err, ErrInvalid) {
				t.Fatalf("invalid upload accepted: %v", err)
			}
			if _, err := os.Stat(m.syncOperationPath(req.OperationID, ".bundle")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid bundle published: %v", err)
			}
			if _, err := m.ReleaseDistributedSyncFence(req.DestinationSlug, req, false); !errors.Is(err, ErrConflict) {
				t.Fatalf("failure released without inspection: %v", err)
			}
			if _, err := m.ReleaseDistributedSyncFence(req.DestinationSlug, req, true); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDistributedSyncCancellationDuringUploadRetainsFence(t *testing.T) {
	m, _ := syncTestGroup(t, &nativeSyncRunner{}, "development")
	req := distributedFenceRequest()
	req.Role, req.DestinationSlug = "destination", "child-production"
	if _, err := m.AcquireDistributedSyncFence(req.DestinationSlug, req); err != nil {
		t.Fatal(err)
	}
	prepareDistributedSafetyBackup(t, m, req)
	data := []byte("selective sync bundle")
	hash := sha256.Sum256(data)
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	result := make(chan error, 1)
	go func() {
		_, err := m.UploadDistributedSyncBundle(req.DestinationSlug, req, int64(len(data)), hex.EncodeToString(hash[:]), reader)
		result <- err
	}()
	if _, err := writer.Write(data[:4]); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CancelDistributedSync(req.DestinationSlug, req); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReleaseDistributedSyncFence(req.DestinationSlug, req, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("active upload released: %v", err)
	}
	if err := m.DeleteBackup(req.DestinationSlug, "52345678-1234-4234-8234-123456789abc"); !errors.Is(err, ErrConflict) {
		t.Fatalf("active upload safety backup deleted: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled upload result: %v", err)
	}
	if _, err := os.Stat(m.syncOperationPath(req.OperationID, ".bundle")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled upload published: %v", err)
	}
	if _, err := m.ReleaseDistributedSyncFence(req.DestinationSlug, req, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("canceled upload released without inspection: %v", err)
	}
	if _, err := m.ReleaseDistributedSyncFence(req.DestinationSlug, req, true); err != nil {
		t.Fatal(err)
	}
}

func TestDistributedSyncImportAppliesSelectedDataAndKeepsFence(t *testing.T) {
	source, sourceRecords := syncTestGroup(t, &nativeSyncRunner{}, "development")
	runner := &nativeSyncRunner{}
	destination, destinationRecords := syncTestGroup(t, runner, "development")
	req := distributedFenceRequest()
	req.DestinationSlug = "child-production"
	req.Selection.Tables = []string{"wp_posts"}
	sourceTheme := filepath.Join(source.root, req.SourceSlug, "files", "public", "wp-content", "themes", "sample-theme")
	destinationTheme := filepath.Join(destination.root, req.DestinationSlug, "files", "public", "wp-content", "themes", "sample-theme")
	if err := os.WriteFile(filepath.Join(sourceTheme, "style.css"), []byte("source"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destinationTheme, ".env"), []byte("destination secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := source.AcquireDistributedSyncFence(req.SourceSlug, req); err != nil {
		t.Fatal(err)
	}
	if _, err := source.ExportDistributedSync(req.SourceSlug, req); err != nil {
		t.Fatal(err)
	}
	source.jobs.Wait()
	bundle, receipt, err := source.OpenDistributedSyncBundleByID(req.SourceSlug, req.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	defer bundle.Close()
	destinationReq := req
	destinationReq.Role = "destination"
	if _, err := destination.AcquireDistributedSyncFence(req.DestinationSlug, destinationReq); err != nil {
		t.Fatal(err)
	}
	prepareDistributedSafetyBackup(t, destination, destinationReq)
	if err := destination.DeleteBackup(req.DestinationSlug, "52345678-1234-4234-8234-123456789abc"); !errors.Is(err, ErrConflict) {
		t.Fatalf("safety backup deleted while fenced: %v", err)
	}
	if _, err := destination.UploadDistributedSyncBundleByID(req.DestinationSlug, req.OperationID, receipt.Size, receipt.SHA256, bundle); err != nil {
		t.Fatal(err)
	}
	if _, err := destination.StartDistributedSyncImport(req.DestinationSlug, destinationReq); err != nil {
		t.Fatal(err)
	}
	destination.jobs.Wait()
	status, err := destination.StartDistributedSyncImport(req.DestinationSlug, destinationReq)
	if err != nil || status.State != "succeeded" {
		t.Fatalf("import status: %#v %v", status, err)
	}
	if data, err := os.ReadFile(filepath.Join(destinationTheme, "style.css")); err != nil || string(data) != "source" {
		t.Fatalf("selected theme: %q %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(destinationTheme, ".env")); err != nil || string(data) != "destination secret" {
		t.Fatalf("protected destination file: %q %v", data, err)
	}
	if len(runner.inputs) != 1 || !strings.Contains(runner.inputs[0], "CREATE TABLE wp_posts") {
		t.Fatalf("selected table was not imported: %v", runner.inputs)
	}
	runner.fakeRunner.mu.Lock()
	var commands []string
	for _, args := range runner.fakeRunner.args {
		commands = append(commands, strings.Join(args, " "))
	}
	runner.fakeRunner.mu.Unlock()
	joined := strings.Join(commands, "\n")
	if !strings.Contains(joined, "search-replace http://child-staging.example.test http://child-production.example.test") ||
		!strings.Contains(joined, "--precise wp_posts") {
		t.Fatalf("selected-table URL rewrite missing: %s", joined)
	}
	destination.mu.Lock()
	err = destination.syncConflictLocked(destinationRecords[req.DestinationSlug])
	destination.mu.Unlock()
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("destination fence released prematurely: %v", err)
	}
	destination.syncRuns = make(map[string]*portalSyncRun)
	if err := destination.recoverPortalSyncs(); err != nil {
		t.Fatal(err)
	}
	destination.mu.Lock()
	err = destination.syncConflictLocked(destinationRecords[req.DestinationSlug])
	destination.mu.Unlock()
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("completed fence lost after restart: %v", err)
	}
	if _, err := destination.ReleaseDistributedSyncFence(req.DestinationSlug, destinationReq, false); err != nil {
		t.Fatal(err)
	}
	if err := destination.DeleteBackup(req.DestinationSlug, "52345678-1234-4234-8234-123456789abc"); err != nil {
		t.Fatalf("cleanup after release: %v", err)
	}
	if err := bundle.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := source.ReleaseDistributedSyncFence(sourceRecords[req.SourceSlug].Slug, req, false); err != nil {
		t.Fatal(err)
	}
}

func TestDistributedSyncImportRejectsInvalidBundleBeforeMutation(t *testing.T) {
	m, records := syncTestGroup(t, &nativeSyncRunner{}, "development")
	req := distributedFenceRequest()
	req.Role, req.DestinationSlug = "destination", "child-production"
	if _, err := m.AcquireDistributedSyncFence(req.DestinationSlug, req); err != nil {
		t.Fatal(err)
	}
	prepareDistributedSafetyBackup(t, m, req)
	data := []byte("not an archive")
	digest := sha256.Sum256(data)
	if _, err := m.UploadDistributedSyncBundle(req.DestinationSlug, req, int64(len(data)), hex.EncodeToString(digest[:]), bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartDistributedSyncImport(req.DestinationSlug, req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	status, err := m.StartDistributedSyncImport(req.DestinationSlug, req)
	if err != nil || status.State != "failed" {
		t.Fatalf("invalid bundle: %#v %v", status, err)
	}
	rec, err := m.lifecycleRecord(records[req.DestinationSlug].Slug)
	if err != nil || rec.Status != "ready" {
		t.Fatalf("invalid bundle mutated destination: %#v %v", rec, err)
	}
	if _, err := m.ReleaseDistributedSyncFence(req.DestinationSlug, req, true); err != nil {
		t.Fatal(err)
	}
}

func TestDistributedSyncImportCancellationFencesMutatedDestination(t *testing.T) {
	source, _ := syncTestGroup(t, &nativeSyncRunner{}, "development")
	runner := &nativeSyncRunner{started: make(chan struct{}), release: make(chan struct{})}
	destination, _ := syncTestGroup(t, runner, "development")
	req := distributedFenceRequest()
	req.DestinationSlug = "child-production"
	if _, err := source.AcquireDistributedSyncFence(req.SourceSlug, req); err != nil {
		t.Fatal(err)
	}
	if _, err := source.ExportDistributedSync(req.SourceSlug, req); err != nil {
		t.Fatal(err)
	}
	source.jobs.Wait()
	bundle, receipt, err := source.OpenDistributedSyncBundle(req.SourceSlug, req)
	if err != nil {
		t.Fatal(err)
	}
	defer bundle.Close()
	destinationReq := req
	destinationReq.Role = "destination"
	if _, err := destination.AcquireDistributedSyncFence(req.DestinationSlug, destinationReq); err != nil {
		t.Fatal(err)
	}
	prepareDistributedSafetyBackup(t, destination, destinationReq)
	if _, err := destination.UploadDistributedSyncBundle(req.DestinationSlug, destinationReq, receipt.Size, receipt.SHA256, bundle); err != nil {
		t.Fatal(err)
	}
	if _, err := destination.StartDistributedSyncImport(req.DestinationSlug, destinationReq); err != nil {
		t.Fatal(err)
	}
	<-runner.started
	if _, err := destination.CancelDistributedSync(req.DestinationSlug, destinationReq); err != nil {
		t.Fatal(err)
	}
	destination.jobs.Wait()
	status, err := destination.StartDistributedSyncImport(req.DestinationSlug, destinationReq)
	if err != nil || status.State != "failed" {
		t.Fatalf("canceled import: %#v %v", status, err)
	}
	rec, err := destination.lifecycleRecord(req.DestinationSlug)
	if err != nil || rec.Status != "failed" {
		t.Fatalf("mutated destination not fenced: %#v %v", rec, err)
	}
	if _, err := destination.ReleaseDistributedSyncFence(req.DestinationSlug, destinationReq, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("canceled import released without inspection: %v", err)
	}
	if _, err := destination.ReleaseDistributedSyncFence(req.DestinationSlug, destinationReq, true); err != nil {
		t.Fatal(err)
	}
}

func TestDistributedSyncImportRequiresPostFenceSafetyBackup(t *testing.T) {
	m, _ := syncTestGroup(t, &nativeSyncRunner{}, "development")
	req := distributedFenceRequest()
	req.Role, req.DestinationSlug = "destination", "child-production"
	id := "52345678-1234-4234-8234-123456789abc"
	if _, err := m.StartBackup(req.DestinationSlug, id); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	if _, err := m.AcquireDistributedSyncFence(req.DestinationSlug, req); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartDistributedSyncSafetyBackup(req.DestinationSlug, id, req); !errors.Is(err, ErrConflict) {
		t.Fatalf("pre-fence backup accepted: %v", err)
	}
	data := []byte("unvalidated bundle")
	hash := sha256.Sum256(data)
	if _, err := m.UploadDistributedSyncBundle(req.DestinationSlug, req, int64(len(data)), hex.EncodeToString(hash[:]), bytes.NewReader(data)); !errors.Is(err, ErrConflict) {
		t.Fatalf("upload without safety backup accepted: %v", err)
	}
}

func TestDistributedSyncSafetyBackupHoldsFenceWhileActive(t *testing.T) {
	runner := &backupRunner{started: make(chan struct{}), continueDump: make(chan struct{})}
	m, _ := syncTestGroup(t, runner, "development")
	req := distributedFenceRequest()
	req.Role, req.DestinationSlug = "destination", "child-production"
	if _, err := m.AcquireDistributedSyncFence(req.DestinationSlug, req); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartDistributedSyncSafetyBackup(req.DestinationSlug, "52345678-1234-4234-8234-123456789abc", req); err != nil {
		t.Fatal(err)
	}
	<-runner.started
	if _, err := m.ReleaseDistributedSyncFence(req.DestinationSlug, req, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("active safety backup released: %v", err)
	}
	close(runner.continueDump)
	m.jobs.Wait()
	if _, err := m.ReleaseDistributedSyncFence(req.DestinationSlug, req, false); err != nil {
		t.Fatal(err)
	}
}

func TestDistributedSyncFailedSafetyBackupRequiresInspection(t *testing.T) {
	m, _ := syncTestGroup(t, &backupRunner{dumpErr: errors.New("backup failed")}, "development")
	req := distributedFenceRequest()
	req.Role, req.DestinationSlug = "destination", "child-production"
	if _, err := m.AcquireDistributedSyncFence(req.DestinationSlug, req); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartDistributedSyncSafetyBackup(req.DestinationSlug, "52345678-1234-4234-8234-123456789abc", req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	if _, err := m.ReleaseDistributedSyncFence(req.DestinationSlug, req, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("failed backup released without inspection: %v", err)
	}
	if _, err := m.ReleaseDistributedSyncFence(req.DestinationSlug, req, true); err != nil {
		t.Fatal(err)
	}
}

func TestDistributedSyncImportRejectsDifferentTablePrefixesBeforeMutation(t *testing.T) {
	source, _ := syncTestGroup(t, &nativeSyncRunner{}, "development")
	destination, _ := syncTestGroup(t, &otherPrefixRunner{}, "development")
	req := distributedFenceRequest()
	req.DestinationSlug = "child-production"
	req.Selection.Tables = []string{"wp_posts"}
	if _, err := source.AcquireDistributedSyncFence(req.SourceSlug, req); err != nil {
		t.Fatal(err)
	}
	if _, err := source.ExportDistributedSync(req.SourceSlug, req); err != nil {
		t.Fatal(err)
	}
	source.jobs.Wait()
	bundle, receipt, err := source.OpenDistributedSyncBundle(req.SourceSlug, req)
	if err != nil {
		t.Fatal(err)
	}
	defer bundle.Close()
	destinationReq := req
	destinationReq.Role = "destination"
	if _, err := destination.AcquireDistributedSyncFence(req.DestinationSlug, destinationReq); err != nil {
		t.Fatal(err)
	}
	prepareDistributedSafetyBackup(t, destination, destinationReq)
	if _, err := destination.UploadDistributedSyncBundle(req.DestinationSlug, destinationReq, receipt.Size, receipt.SHA256, bundle); err != nil {
		t.Fatal(err)
	}
	if _, err := destination.StartDistributedSyncImport(req.DestinationSlug, destinationReq); err != nil {
		t.Fatal(err)
	}
	destination.jobs.Wait()
	status, err := destination.StartDistributedSyncImport(req.DestinationSlug, destinationReq)
	if err != nil || status.State != "failed" {
		t.Fatalf("prefix mismatch: %#v %v", status, err)
	}
	rec, err := destination.lifecycleRecord(req.DestinationSlug)
	if err != nil || rec.Status != "ready" {
		t.Fatalf("prefix mismatch mutated destination: %#v %v", rec, err)
	}
	if _, err := destination.ReleaseDistributedSyncFence(req.DestinationSlug, destinationReq, true); err != nil {
		t.Fatal(err)
	}
}
