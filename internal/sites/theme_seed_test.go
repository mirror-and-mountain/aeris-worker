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
	"testing"
)

func TestThemeSeedCreatesFreshStandaloneEnvironment(t *testing.T) {
	source, records := syncTestGroup(t, &nativeSyncRunner{}, "development")
	fence := distributedFenceRequest()
	theme := filepath.Join(source.root, fence.SourceSlug, "files", "public", "wp-content", "themes", "sample-theme")
	if err := os.Mkdir(filepath.Join(theme, ".git"), 0700); err != nil {
		t.Fatal(err)
	}

	for name, content := range map[string]string{"style.css": "source-theme", ".env": "secret", ".git/config": "secret", "auth.json": "same-worker-copy"} {
		if err := os.WriteFile(filepath.Join(theme, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(theme, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := source.AcquireDistributedSyncFence(fence.SourceSlug, fence); err != nil {
		t.Fatal(err)
	}
	if _, err := source.ExportThemeSeed(fence.SourceSlug, fence); err != nil {
		t.Fatal(err)
	}
	source.jobs.Wait()
	status, err := source.ExportThemeSeed(fence.SourceSlug, fence)
	if err != nil || status.Phase != "exported" {
		t.Fatalf("theme export: %#v %v", status, err)
	}
	if _, err := source.ExportDistributedSync(fence.SourceSlug, fence); !errors.Is(err, ErrConflict) {
		t.Fatalf("export mode changed: %v", err)
	}
	reader, _, err := source.OpenDistributedSyncBundle(fence.SourceSlug, fence)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}

	runner := &fakeRunner{}
	destination := newTestManager(t, runner)
	if _, err := destination.UploadRestore(fence.OperationID, status.Size, status.SHA256, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	req := validRequest(t)
	req.Slug, req.ThemeSlug, req.Environment, req.ThemeSource = fence.DestinationSlug, "sample-theme", fence.Destination, "seed"
	allocation := DefaultAllocation(req.Environment)
	req.Resources = &allocation
	req.ThemeSeed = &ThemeSeedRequest{OperationID: fence.OperationID, Size: status.Size, SHA256: status.SHA256,
		Source: RestoreExternalSource{SiteSlug: fence.SourceSlug, Environment: fence.Source}}

	wrong := req
	badSeed := *req.ThemeSeed
	badSeed.Source.SiteSlug = "other-source"
	wrong.ThemeSeed = &badSeed
	if _, err := destination.Create(wrong); err == nil {
		t.Fatal("seed with a different source was accepted")
	}
	corrupt := append([]byte(nil), data...)
	corrupt[len(corrupt)/2] ^= 0xff
	upload := destination.restorePath(fence.OperationID, ".tar.gz")
	if err := os.WriteFile(upload, corrupt, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := destination.Create(req); err == nil {
		t.Fatal("changed seed bytes were accepted")
	}
	if _, err := os.Stat(filepath.Join(destination.root, req.Slug)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid seed created a destination: %v", err)
	}
	if err := os.WriteFile(upload, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := destination.Create(req); err != nil {
		t.Fatal(err)
	}
	destination.jobs.Wait()
	rec, err := destination.Get(req.Slug)
	if err != nil || rec.Status != "ready" || rec.SourceSiteSlug != "" || rec.ThemeSlug != records[fence.SourceSlug].ThemeSlug {
		t.Fatalf("fresh standalone site: %#v %v", rec, err)
	}
	seed := filepath.Join(destination.root, req.Slug, "seed-theme")
	for name, expected := range map[string]string{"style.css": "source-theme", "auth.json": "same-worker-copy"} {
		got, err := os.ReadFile(filepath.Join(seed, name))
		if err != nil || string(got) != expected {
			t.Fatalf("seed %s = %q, %v", name, got, err)
		}
	}
	for _, name := range []string{".env", ".git", "link"} {
		if _, err := os.Lstat(filepath.Join(seed, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("excluded theme entry %s present: %v", name, err)
		}
	}
	if !contains(runner.envs[1], "SITE_THEME_SOURCE=site") || !contains(runner.envs[1], "SITE_ADMIN_PASSWORD="+req.AdminPassword) ||
		!contains(runner.args[1], filepath.Join(destination.templates, "compose.seed.yaml")) {
		t.Fatal("fresh setup did not receive the seed and submitted administrator password")
	}
	metadata, err := os.ReadFile(filepath.Join(destination.root, req.Slug, "site.json"))
	if err != nil || bytes.Contains(metadata, []byte(req.AdminPassword)) {
		t.Fatal("administrator password was persisted")
	}
	if _, err := destination.StartRestore("other", RestoreRequest{OperationID: fence.OperationID, Size: status.Size, SHA256: status.SHA256}); !errors.Is(err, ErrConflict) {
		t.Fatalf("seed upload reused for restore: %v", err)
	}
	if _, err := destination.CancelThemeSeedUpload(RestoreReceipt{OperationID: fence.OperationID, Size: status.Size, SHA256: status.SHA256}); !errors.Is(err, ErrConflict) {
		t.Fatalf("bound seed upload was canceled: %v", err)
	}
	other := req
	other.Slug = "other"
	if _, err := destination.Create(other); !errors.Is(err, ErrConflict) {
		t.Fatalf("seed upload reused for another destination: %v", err)
	}
	if _, err := source.ReleaseDistributedSyncFence(fence.SourceSlug, fence, false); err != nil {
		t.Fatal(err)
	}
	if err := destination.DeleteRestoreBundle(fence.OperationID); err != nil {
		t.Fatal(err)
	}
}

func TestThemeSeedCanJoinExistingWorkerGroupWithoutAnotherSiteSlot(t *testing.T) {
	source, _ := syncTestGroup(t, &nativeSyncRunner{}, "development")
	fence := distributedFenceRequest()
	if _, err := source.AcquireDistributedSyncFence(fence.SourceSlug, fence); err != nil {
		t.Fatal(err)
	}
	if _, err := source.ExportThemeSeed(fence.SourceSlug, fence); err != nil {
		t.Fatal(err)
	}
	source.jobs.Wait()
	bundle, receipt, err := source.OpenDistributedSyncBundle(fence.SourceSlug, fence)
	if err != nil {
		t.Fatal(err)
	}
	defer bundle.Close()

	destination := newTestManager(t, &fakeRunner{})
	destination.siteLimit = 1
	root := validRequest(t)
	root.Slug, root.ThemeSlug, root.Environment = "local-root", "sample-theme", "development"
	allocation := DefaultAllocation(root.Environment)
	root.Resources = &allocation
	if _, err := destination.Create(root); err != nil {
		t.Fatal(err)
	}
	destination.jobs.Wait()
	if current, err := destination.Get(root.Slug); err != nil || current.Status != "ready" {
		t.Fatalf("group root not ready: %#v %v", current, err)
	}
	if _, err := destination.UploadRestore(fence.OperationID, receipt.Size, receipt.SHA256, bundle); err != nil {
		t.Fatal(err)
	}
	req := validRequest(t)
	req.Slug, req.ThemeSlug, req.Environment, req.ThemeSource, req.SourceSiteSlug = fence.DestinationSlug, "sample-theme", fence.Destination, "seed", root.Slug
	allocation = DefaultAllocation(req.Environment)
	req.Resources = &allocation
	req.ThemeSeed = &ThemeSeedRequest{OperationID: fence.OperationID, Size: receipt.Size, SHA256: receipt.SHA256,
		Source: RestoreExternalSource{SiteSlug: fence.SourceSlug, Environment: fence.Source}}
	req.AutoPort, req.Port = true, 0
	wrong := req
	wrong.ThemeSlug = "other-theme"
	if _, err := destination.Create(wrong); err == nil {
		t.Fatal("seed joined a group with a different theme")
	}
	journal, err := destination.readRestore(fence.OperationID)
	if err != nil || journal.Seed != nil {
		t.Fatalf("rejected group bound the seed: %#v %v", journal.Seed, err)
	}
	if _, err := destination.Create(req); err != nil {
		t.Fatal(err)
	}
	destination.jobs.Wait()
	created, err := destination.Get(req.Slug)
	if err != nil || created.Status != "ready" || created.SourceSiteSlug != root.Slug {
		t.Fatalf("grouped seed site: %#v %v", created, err)
	}
	status, err := destination.ResourceStatus()
	if err != nil || status.SitesReserved != 1 || status.EnvironmentsRegistered != 2 {
		t.Fatalf("group capacity: %#v %v", status, err)
	}
	journal, err = destination.readRestore(fence.OperationID)
	if err != nil || journal.Seed == nil || journal.Seed.Root != root.Slug {
		t.Fatalf("seed group binding missing: %#v %v", journal.Seed, err)
	}
}

func TestRecoverRestoresRemovesInterruptedThemeSeedStage(t *testing.T) {
	manager := newTestManager(t, &fakeRunner{})
	stage := filepath.Join(manager.restoreDir(), ".theme-seed-interrupted")
	if err := os.MkdirAll(stage, 0700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(stage, "auth.json"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := manager.recoverRestores(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(stage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted theme seed stage remains: %v", err)
	}
}

func TestThemeSeedCopyHonorsCancellation(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "style.css"), []byte("theme"), 0600); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var entries int
	var size int64
	destination := t.TempDir()
	if err := copyThemeDirectory(ctx, dir, destination, &entries, &size); !errors.Is(err, context.Canceled) {
		t.Fatalf("theme copy did not stop on cancellation: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(destination, "style.css")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled theme copy created a file: %v", err)
	}
}

func TestCancelThemeSeedUploadFencesInFlightAndLateUploads(t *testing.T) {
	manager := newTestManager(t, &fakeRunner{})
	id := "12345678-1234-4234-8234-123456789abc"
	data := []byte("abc")
	digest := sha256.Sum256(data)
	receipt := RestoreReceipt{OperationID: id, Size: int64(len(data)), SHA256: hex.EncodeToString(digest[:])}
	reader, writer := io.Pipe()
	result := make(chan error, 1)
	go func() {
		_, err := manager.UploadRestore(id, receipt.Size, receipt.SHA256, reader)
		result <- err
	}()
	if _, err := writer.Write(data[:1]); err != nil {
		t.Fatal(err)
	}
	active, err := manager.CancelThemeSeedUpload(receipt)
	if err != nil || !active {
		t.Fatalf("cancel did not report active upload: %v %v", active, err)
	}
	if _, err := writer.Write(data[1:]); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, ErrConflict) {
		t.Fatalf("canceled upload was published: %v", err)
	}
	active, err = manager.CancelThemeSeedUpload(receipt)
	if err != nil || active {
		t.Fatalf("canceled upload did not drain: %v %v", active, err)
	}
	if _, err := manager.UploadRestore(id, receipt.Size, receipt.SHA256, bytes.NewReader(data)); !errors.Is(err, ErrConflict) {
		t.Fatalf("late upload was accepted: %v", err)
	}
	if err := manager.recoverRestores(); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.UploadRestore(id, receipt.Size, receipt.SHA256, bytes.NewReader(data)); !errors.Is(err, ErrConflict) {
		t.Fatalf("cancellation was not durable: %v", err)
	}
	if _, err := os.Lstat(manager.restorePath(id, ".tar.gz")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled upload remains: %v", err)
	}
}
