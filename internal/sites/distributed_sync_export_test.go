package sites

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

type blockingExportRunner struct {
	nativeSyncRunner
	started chan struct{}
}

func (r *blockingExportRunner) RunSplit(ctx context.Context, _ string, _, _ []string, _, _ io.Writer) error {
	close(r.started)
	<-ctx.Done()
	return ctx.Err()
}

func TestDistributedSyncExportBindsSelectionAndHoldsFenceDuringTransfer(t *testing.T) {
	runner := &nativeSyncRunner{}
	m, records := syncTestGroup(t, runner, "development")
	req := distributedFenceRequest()
	req.Selection.Tables = []string{"wp_posts"}
	source := records[req.SourceSlug]
	theme := filepath.Join(m.root, source.Slug, "files", "public", "wp-content", "themes", "sample-theme")
	for name, content := range map[string]string{"style.css": "theme", ".env": "secret", "auth.json": "secret"} {
		if err := os.WriteFile(filepath.Join(theme, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.AcquireDistributedSyncFence(req.SourceSlug, req); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ExportDistributedSync(req.SourceSlug, req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	status, err := m.ExportDistributedSync(req.SourceSlug, req)
	if err != nil || status.Phase != "exported" || status.Size == 0 || len(status.SHA256) != 64 {
		t.Fatalf("export: %#v %v", status, err)
	}
	reader, _, err := m.OpenDistributedSyncBundle(req.SourceSlug, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReleaseDistributedSyncFence(req.SourceSlug, req, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("active transfer was released: %v", err)
	}
	stage := filepath.Join(t.TempDir(), "stage")
	manifest, err := extractDistributedSyncBundle(context.Background(), reader, stage, RestoreExternalSource{
		SiteSlug: source.Slug, Environment: source.Environment,
	}, source.Application, source.ThemeSlug, req.Selection)
	if err != nil || manifest.TablePrefix != "wp_" {
		t.Fatalf("extract: %#v %v", manifest, err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	files := filepath.Join(stage, "files", "public", "wp-content")
	data, err := os.ReadFile(filepath.Join(files, "themes", "sample-theme", "style.css"))
	if err != nil || string(data) != "theme" {
		t.Fatalf("selected theme: %q %v", data, err)
	}
	for _, path := range []string{"themes/sample-theme/.env", "themes/sample-theme/auth.json", "plugins", "uploads"} {
		if _, err := os.Lstat(filepath.Join(files, path)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unselected or protected path present: %s (%v)", path, err)
		}
	}
	if len(runner.splitArgs) != 1 || !contains(runner.splitArgs[0], "wp_posts") {
		t.Fatalf("selected table export not used: %v", runner.splitArgs)
	}
	if _, err := m.ReleaseDistributedSyncFence(req.SourceSlug, req, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.syncOperationPath(req.OperationID, ".bundle")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private export not deleted: %v", err)
	}
}

func TestDistributedSyncExportRejectsUnsafeSourceAndRequiresInspection(t *testing.T) {
	m, records := syncTestGroup(t, &nativeSyncRunner{}, "development")
	req := distributedFenceRequest()
	source := records[req.SourceSlug]
	theme := filepath.Join(m.root, source.Slug, "files", "public", "wp-content", "themes", "sample-theme")
	if err := os.Symlink("/etc/passwd", filepath.Join(theme, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AcquireDistributedSyncFence(req.SourceSlug, req); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ExportDistributedSync(req.SourceSlug, req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	status, err := m.ExportDistributedSync(req.SourceSlug, req)
	if err != nil || status.State != "failed" {
		t.Fatalf("unsafe export: %#v %v", status, err)
	}
	if _, err := m.ReleaseDistributedSyncFence(req.SourceSlug, req, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("uninspected release: %v", err)
	}
	if _, err := m.ReleaseDistributedSyncFence(req.SourceSlug, req, true); err != nil {
		t.Fatal(err)
	}
}

func TestDistributedSyncCancellationPreventsExportAndNewReaders(t *testing.T) {
	for _, exported := range []bool{false, true} {
		t.Run(map[bool]string{false: "before export", true: "after export"}[exported], func(t *testing.T) {
			m, _ := syncTestGroup(t, &nativeSyncRunner{}, "development")
			req := distributedFenceRequest()
			if _, err := m.AcquireDistributedSyncFence(req.SourceSlug, req); err != nil {
				t.Fatal(err)
			}
			if exported {
				if _, err := m.ExportDistributedSync(req.SourceSlug, req); err != nil {
					t.Fatal(err)
				}
				m.jobs.Wait()
			}
			if _, err := m.CancelDistributedSync(req.SourceSlug, req); err != nil {
				t.Fatal(err)
			}
			status, err := m.DistributedSyncStatus(req.SourceSlug, req)
			if err != nil || status.State != "running" {
				t.Fatalf("inspect canceled fence: %#v %v", status, err)
			}
			if _, err := m.ExportDistributedSync(req.SourceSlug, req); !errors.Is(err, ErrConflict) {
				t.Fatalf("canceled export accepted: %v", err)
			}

			reader, _, err := m.OpenDistributedSyncBundle(req.SourceSlug, req)
			if reader != nil {
				reader.Close()
			}
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("canceled bundle opened: %v", err)
			}
			if _, err := m.ReleaseDistributedSyncFence(req.SourceSlug, req, false); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDistributedSyncInspectionDoesNotStartExport(t *testing.T) {
	m, _ := syncTestGroup(t, &nativeSyncRunner{}, "development")
	req := distributedFenceRequest()
	if _, err := m.AcquireDistributedSyncFence(req.SourceSlug, req); err != nil {
		t.Fatal(err)
	}
	status, err := m.DistributedSyncStatus(req.SourceSlug, req)
	if err != nil || status.Phase != "fenced" || status.Size != 0 {
		t.Fatalf("inspect fence: %#v %v", status, err)
	}
	if _, err := os.Stat(m.syncOperationPath(req.OperationID, ".bundle")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("inspection started an export: %v", err)
	}
}

func TestDistributedSyncExportKeepsFenceUntilEveryReaderCloses(t *testing.T) {
	m, _ := syncTestGroup(t, &nativeSyncRunner{}, "development")
	req := distributedFenceRequest()
	if _, err := m.AcquireDistributedSyncFence(req.SourceSlug, req); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ExportDistributedSync(req.SourceSlug, req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	first, _, err := m.OpenDistributedSyncBundle(req.SourceSlug, req)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := m.OpenDistributedSyncBundle(req.SourceSlug, req)
	if err != nil {
		first.Close()
		t.Fatal(err)
	}
	defer second.Close()
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReleaseDistributedSyncFence(req.SourceSlug, req, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("fence released while second reader was open: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReleaseDistributedSyncFence(req.SourceSlug, req, false); err != nil {
		t.Fatal(err)
	}
}

func TestDistributedSyncExportRejectsUnconfirmedJournalOutcome(t *testing.T) {
	m, records := syncTestGroup(t, &nativeSyncRunner{}, "development")
	req := distributedFenceRequest()
	if _, err := m.AcquireDistributedSyncFence(req.SourceSlug, req); err != nil {
		t.Fatal(err)
	}

	if _, err := m.ExportDistributedSync(req.SourceSlug, req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	m.mu.Lock()
	m.syncRuns[groupRoot(records[req.SourceSlug])].op.State = "failed"
	m.mu.Unlock()
	if _, err := m.AcquireDistributedSyncFence(req.SourceSlug, req); !errors.Is(err, ErrConflict) {
		t.Fatalf("unconfirmed fence accepted: %v", err)
	}
	if _, err := m.ExportDistributedSync(req.SourceSlug, req); !errors.Is(err, ErrConflict) {
		t.Fatalf("unconfirmed export accepted: %v", err)
	}
	if reader, _, err := m.OpenDistributedSyncBundle(req.SourceSlug, req); !errors.Is(err, ErrConflict) {
		if reader != nil {
			reader.Close()
		}
		t.Fatalf("unconfirmed bundle opened: %v", err)
	}
	if _, err := m.ReleaseDistributedSyncFence(req.SourceSlug, req, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("unconfirmed fence released: %v", err)
	}
}

func TestDistributedSyncCancellationInterruptsActiveExport(t *testing.T) {
	runner := &blockingExportRunner{started: make(chan struct{})}
	m, _ := syncTestGroup(t, runner, "development")
	req := distributedFenceRequest()
	req.Selection.Database = true
	if _, err := m.AcquireDistributedSyncFence(req.SourceSlug, req); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ExportDistributedSync(req.SourceSlug, req); err != nil {
		t.Fatal(err)
	}
	<-runner.started
	if _, err := m.CancelDistributedSync(req.SourceSlug, req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	status, err := m.AcquireDistributedSyncFence(req.SourceSlug, req)
	if err != nil || status.State != "inspection_required" {
		t.Fatalf("canceled export fence: %#v %v", status, err)
	}
	if _, err := m.ReleaseDistributedSyncFence(req.SourceSlug, req, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("canceled export released without inspection: %v", err)
	}
	if _, err := m.ReleaseDistributedSyncFence(req.SourceSlug, req, true); err != nil {
		t.Fatal(err)
	}
}
