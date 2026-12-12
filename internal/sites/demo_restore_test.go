package sites

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/backup"
	"github.com/mirror-and-mountain/aeris-worker/internal/runtimerelease"
)

func demoTestRuntime(t *testing.T, m *Manager, character string) runtimerelease.Snapshot {
	t.Helper()
	digest := "sha256:" + strings.Repeat(character, 64)
	manifest := runtimerelease.Manifest{SchemaVersion: 1, Version: "v1.0.0", SourceCommit: strings.Repeat("b", 40),
		SiteUID: 33, SiteGID: 33, MariaDBSeries: "10.11", Images: map[string]string{"mariadb": "docker.io/library/mariadb@" + digest}}
	for _, name := range []string{"runtime", "development-tools", "setup", "ssh", "editor"} {
		manifest.Images[name] = "ghcr.io/mirror-and-mountain/aeris-worker-" + name + "@" + digest
	}
	templates := map[string]runtimerelease.File{}
	for _, name := range []string{"Dockerfile", "compose.yaml", "compose.dev.yaml", "compose.setup.yaml",
		"compose.ssh.yaml", "compose.editor.yaml", "compose.sync.yaml", "compose.seed.yaml", "compose.ssh.sync.yaml",
		"compose.dns.yaml", "compose.dns.base.yaml", "compose.dns.dev.yaml", "compose.dns.setup.yaml",
		"compose.dns.ssh.yaml", "compose.dns.editor.yaml"} {
		content, err := os.ReadFile(filepath.Join("..", "..", "deploy", "wordpress", name))
		if err != nil {
			t.Fatal(err)
		}
		templates[name] = runtimerelease.File{Data: content, Mode: 0600}
	}
	snapshot, err := runtimerelease.Retain(m.root, "ghcr.io/mirror-and-mountain/aeris-worker-release@"+digest,
		runtimerelease.Bundle{Manifest: manifest, Templates: templates})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestDemoRestoreUsesRuntimeRecordedInBackup(t *testing.T) {
	for _, kind := range []string{"pinned", "legacy", "invalid", "unknown"} {
		t.Run(kind, func(t *testing.T) {
			runner := &restoreRunner{}
			m, _, req := restoreFixture(t, runner)
			m.publicURLs = true
			source := demoTestRuntime(t, m, "a")
			selected := demoTestRuntime(t, m, "c")
			m.runtimeDefault = &selected
			var runtime *backup.Runtime
			if kind == "pinned" || kind == "invalid" {
				runtime = &backup.Runtime{Release: source, SiteUID: "1234", SiteGID: "1235"}
			}
			if kind == "invalid" {
				runtime.Release.Fingerprint = strings.Repeat("0", 64)
			}
			bundle := restoreArchiveWithRuntime(t, "example", "theme", "production", runtime, kind != "unknown")
			sum := sha256.Sum256(bundle)
			req.Size, req.SHA256 = int64(len(bundle)), hex.EncodeToString(sum[:])
			uploadFixture(t, m, bundle, req)
			allocation := DefaultAllocation("development")
			req.Create = &RestoreCreate{ThemeSlug: "theme", Environment: "development", Title: "Demo",
				PublicURL: "https://demo.example.test", ManagedIngress: true, Resources: &allocation}
			req.ExternalSource = &RestoreExternalSource{SiteSlug: "example", Environment: "production"}
			request := DemoRestoreRequest{Restore: req, Options: DemoRestoreOptions{LifetimeSeconds: 3600},
				Administrator: WordPressAdministratorRequest{Username: "demo", Email: "demo@example.test", Password: "strong-password-123"}}
			if _, err := m.StartDemoRestore("demo-runtime", request); err != nil {
				t.Fatal(err)
			}
			m.jobs.Wait()
			status, err := m.RestoreStatus("demo-runtime", req.OperationID)
			if err != nil {
				t.Fatal(err)
			}
			rec, err := m.lifecycleRecord("demo-runtime")
			if err != nil {
				t.Fatal(err)
			}
			if kind == "invalid" || kind == "unknown" {
				if status.State != "failed" {
					t.Fatalf("invalid source runtime was accepted: %#v", status)
				}
				for _, command := range runner.commands {
					if strings.Contains(command, "up -d --wait mariadb") {
						t.Fatal("database started before source runtime verification")
					}
				}
				return
			}
			if status.State != "succeeded" {
				t.Fatalf("demo restore failed: %#v", status)
			}
			if kind == "legacy" {
				if rec.Runtime != nil {
					t.Fatal("legacy backup unexpectedly received the worker default")
				}
			} else if rec.Runtime == nil || rec.Runtime.Release.Reference != source.Reference ||
				rec.Runtime.SiteUID != m.siteUID || rec.Runtime.SiteGID != m.siteGID {
				t.Fatalf("demo did not retain the source release with destination ownership: %#v", rec.Runtime)
			}
		})
	}
}

func TestDemoRestoreResetsBeforeStartingAndDoesNotPersistPassword(t *testing.T) {
	for _, failure := range []string{"", "demo-reset", "--force-recreate"} {
		t.Run("failure="+failure, func(t *testing.T) {
			fail := failure != ""
			runner := &restoreRunner{fail: failure}
			m, bundle, req := restoreFixture(t, runner)
			var firstReady time.Time
			m.checkReady = func(_ context.Context, rec record) error {
				if rec.Demo.StartedAt == nil {
					firstReady = time.Now().UTC()
				}
				return nil
			}
			m.publicURLs = true
			uploadFixture(t, m, bundle, req)
			allocation := DefaultAllocation("development")
			req.Create = &RestoreCreate{ThemeSlug: "theme", Environment: "development", Title: "Demo",
				PublicURL: "https://demo.example.test", ManagedIngress: true, Resources: &allocation}
			req.ExternalSource = &RestoreExternalSource{SiteSlug: "example", Environment: "production"}
			password := "demo-secret-password-123"
			request := DemoRestoreRequest{Restore: req, Options: DemoRestoreOptions{LifetimeSeconds: 3600, ResetTables: []string{"custom_posts"}},
				Administrator: WordPressAdministratorRequest{Username: "demo-admin", Email: "demo@example.test", Password: password}}
			status, err := m.StartDemoRestore("demo-example", request)
			if err != nil || status.State != "queued" {
				t.Fatalf("start demo = %#v %v", status, err)
			}
			m.jobs.Wait()
			status, err = m.RestoreStatus("demo-example", req.OperationID)
			if err != nil {
				t.Fatal(err)
			}
			rec, err := m.lifecycleRecord("demo-example")
			if err != nil {
				t.Fatal(err)
			}
			if fail {
				if status.State != "failed" || rec.Status != "failed" || rec.Demo == nil ||
					(failure == "demo-reset" && rec.Demo.ExpiresAt != nil) {
					t.Fatalf("failed reset left unexpected state: %#v %#v", status, rec)
				}
			} else {
				if status.State != "succeeded" || rec.Status != "ready" || rec.Demo == nil || rec.Demo.ExpiresAt == nil ||
					time.Until(*rec.Demo.ExpiresAt) < 59*time.Minute || time.Until(*rec.Demo.ExpiresAt) > time.Hour {
					t.Fatalf("demo lifetime did not start at readiness: %#v %#v", status, rec)
				}
				if rec.Demo.StartedAt == nil || rec.Demo.StartedAt.Before(firstReady) ||
					rec.Demo.LifetimeSeconds != 3600 || rec.Demo.ExpiresAt.Sub(*rec.Demo.StartedAt) != time.Hour {
					t.Fatal("demo countdown does not match the authoritative ready deadline")
				}
				before := *rec.Demo.ExpiresAt
				if err := m.activateDemoClock(context.Background(), rec.Slug); err == nil {
					t.Fatal("demo clock was allowed to restart")
				}
				persisted, err := m.lifecycleRecord(rec.Slug)
				if err != nil || !persisted.Demo.ExpiresAt.Equal(before) {
					t.Fatal("persisted demo clock changed after a duplicate activation")
				}
			}
			reset, start, countdown := -1, -1, -1
			for index, command := range runner.commands {
				if strings.Contains(command, " eval ") {
					reset = index
				}
				if strings.Contains(command, "up -d --build") {
					start = index
				}
				if strings.Contains(command, "--force-recreate") {
					countdown = index
					env := runner.environments[index]
					if !contains(env, "AERIS_ENVIRONMENT_TYPE=demo") || !contains(env, "AERIS_DEMO_LIFETIME_SECONDS=3600") ||
						!contains(env, "AERIS_DEMO_STARTED_AT="+strconv.FormatInt(rec.Demo.StartedAt.Unix(), 10)) ||
						!contains(env, "AERIS_DEMO_EXPIRES_AT="+strconv.FormatInt(rec.Demo.ExpiresAt.Unix(), 10)) {
						t.Fatal("PHP containers did not receive the persisted demo countdown")
					}
				}
				if strings.Contains(command, password) {
					t.Fatal("administrator password was included in a command")
				}
			}
			if reset < 0 || (!fail && (start <= reset || countdown <= start)) || (failure == "demo-reset" && start >= 0) {
				t.Fatalf("unsafe reset/start ordering: reset=%d start=%d", reset, start)
			}
			if !strings.Contains(runner.commands[reset], " run -T ") {
				t.Fatal("demo reset does not disable TTY allocation for private input")
			}
			for _, name := range []string{
				filepath.Join(m.root, "demo-example", "site.json"),
				filepath.Join(m.root, "demo-example", "restore.log"),
				m.restorePath(req.OperationID, ".json"),
			} {
				data, err := os.ReadFile(name)
				if err != nil || strings.Contains(string(data), password) {
					t.Fatalf("password persisted or file unreadable: %s (%v)", name, err)
				}
			}

			if _, err := m.StartDemoRestore("demo-example", request); !errors.Is(err, ErrConflict) {
				t.Fatalf("credential resubmission must require status reconciliation: %v", err)
			}
			receipt := RestoreReceipt{OperationID: req.OperationID, Size: req.Size, SHA256: req.SHA256}
			if _, err := m.CancelThemeSeedUpload(receipt); !errors.Is(err, ErrConflict) {
				t.Fatalf("accepted demo restore was incorrectly canceled as an unbound upload: %v", err)
			}
			req.Demo = &request.Options
			if _, err := m.StartRestore("other", req); !errors.Is(err, ErrInvalid) {
				t.Fatalf("ordinary restore accepted demo options: %v", err)
			}
		})
	}
}

func TestCanceledDemoUploadFencesLateCredentialSubmission(t *testing.T) {
	m, bundle, req := restoreFixture(t, &restoreRunner{})
	m.publicURLs = true
	uploadFixture(t, m, bundle, req)
	receipt := RestoreReceipt{OperationID: req.OperationID, Size: req.Size, SHA256: req.SHA256}
	if active, err := m.CancelThemeSeedUpload(receipt); err != nil || active {
		t.Fatalf("cancel uploaded demo bundle: active=%v err=%v", active, err)
	}
	allocation := DefaultAllocation("development")
	req.Create = &RestoreCreate{ThemeSlug: "theme", Environment: "development", Title: "Demo",
		PublicURL: "https://demo.example.test", ManagedIngress: true, Resources: &allocation}
	req.ExternalSource = &RestoreExternalSource{SiteSlug: "example", Environment: "production"}
	_, err := m.StartDemoRestore("demo-canceled", DemoRestoreRequest{Restore: req, Options: DemoRestoreOptions{LifetimeSeconds: 3600},
		Administrator: WordPressAdministratorRequest{Username: "demo", Email: "demo@example.test", Password: "strong-password-123"}})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("canceled demo accepted a late restore: %v", err)
	}
	if _, err := m.lifecycleRecord("demo-canceled"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("late restore reserved a demo site: %v", err)
	}
}

func TestActiveDemoRejectsMutationsAndGroupRestores(t *testing.T) {
	m, bundle, req := restoreFixture(t, &restoreRunner{})
	rec, err := m.lifecycleRecord("example")
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(time.Hour).UTC()
	rec.Demo = &demoRecord{ProvisionDeadline: deadline, ExpiresAt: &deadline}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	if _, err := m.TrackSiteRequest(rec.Slug); !errors.Is(err, ErrConflict) {
		t.Fatalf("active demo accepted a mutation: %v", err)
	}
	site, err := m.siteWithReservationLocked(rec)
	if err != nil || !site.IsDemo || site.DemoExpiresAt == nil || !site.DemoExpiresAt.Equal(deadline) {
		t.Fatalf("demo status not reported: %#v %v", site, err)
	}
	uploadFixture(t, m, bundle, req)
	if _, err := m.StartRestore(rec.Slug, req); !errors.Is(err, ErrConflict) {
		t.Fatalf("ordinary restore accepted active demo: %v", err)
	}
	allocation := DefaultAllocation("development")
	m.mu.Lock()
	_, err = m.reserveRestoreSite("demo-child", RestoreCreate{
		ThemeSlug: "theme", Environment: "development", SourceSiteSlug: rec.Slug,
		Title: "Child", Resources: &allocation,
	}, nil)
	m.mu.Unlock()
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("demo accepted as restore group root: %v", err)
	}
	_, err = m.Create(Request{Slug: "demo-child", ThemeSource: "site", SourceSiteSlug: rec.Slug,
		Environment: "development", Title: "Child", AutoPort: true, Resources: &allocation,
		AdminUser: "admin", AdminEmail: "admin@example.test", AdminPassword: "test-password-123"})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("demo accepted as create group root: %v", err)
	}
}

func TestDemoRestoreRejectsDropInBeforeRunningWordPress(t *testing.T) {
	runner := &restoreRunner{}
	m, bundle, req := restoreFixture(t, runner)
	stage := filepath.Join(t.TempDir(), "backup")
	manifest, err := backup.Extract(bytes.NewReader(bundle), stage)
	if err != nil {
		t.Fatal(err)
	}
	dropIn := filepath.Join(stage, "files", "public", "wp-content", "object-cache.php")
	if err := os.WriteFile(dropIn, []byte("<?php"), 0600); err != nil {
		t.Fatal(err)
	}
	var updated bytes.Buffer
	if err := backup.Write(&updated, filepath.Join(stage, "files"), filepath.Join(stage, "database.sql"), manifest); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(updated.Bytes())
	req.Size, req.SHA256 = int64(updated.Len()), hex.EncodeToString(digest[:])
	uploadFixture(t, m, updated.Bytes(), req)
	m.publicURLs = true
	allocation := DefaultAllocation("development")
	req.Create = &RestoreCreate{ThemeSlug: "theme", Environment: "development", Title: "Demo",
		PublicURL: "https://demo.example.test", ManagedIngress: true, Resources: &allocation}
	req.ExternalSource = &RestoreExternalSource{SiteSlug: "example", Environment: "production"}
	_, err = m.StartDemoRestore("demo-cached", DemoRestoreRequest{Restore: req, Options: DemoRestoreOptions{LifetimeSeconds: 3600},
		Administrator: WordPressAdministratorRequest{Username: "demo", Email: "demo@example.test", Password: "strong-password-123"}})
	if err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	status, err := m.RestoreStatus("demo-cached", req.OperationID)
	if err != nil || status.State != "failed" {
		t.Fatalf("unsafe demo did not fail before starting containers: %#v %v %v", status, err, runner.commands)
	}
	for _, command := range runner.commands {
		if !strings.Contains(command, " stop ") {
			t.Fatalf("unsafe demo ran a command before rejection: %s", command)
		}
	}
}
