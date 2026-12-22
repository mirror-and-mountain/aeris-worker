package sites

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/backup"
)

type backupRunner struct {
	mu           sync.Mutex
	commands     []string
	dumpErr      error
	started      chan struct{}
	continueDump chan struct{}
	stopped      bool
}

func (r *backupRunner) Run(_ context.Context, _ string, args, _ []string, output io.Writer) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	command := strings.Join(args, " ")
	r.commands = append(r.commands, command)
	if len(args) > 0 && args[len(args)-1] == "stop" {
		r.stopped = true
	}
	if contains(args, "up") {
		r.stopped = false
	}
	if strings.Contains(command, "config get table_prefix") {
		_, _ = io.WriteString(output, "custom_\n")
	}
	return nil
}

func (r *backupRunner) RunSplit(_ context.Context, _ string, args, _ []string, output, _ io.Writer) error {
	r.mu.Lock()
	if contains(args, "ps") && contains(args, "--format") {
		defer r.mu.Unlock()
		data := healthyRuntimeJSON
		if r.stopped {
			data = `[{"Service":"wordpress","State":"exited"},{"Service":"mariadb","State":"exited"}]`
		}
		_, err := io.WriteString(output, data)
		return err
	}
	r.commands = append(r.commands, strings.Join(args, " "))
	r.mu.Unlock()
	if r.started != nil {
		close(r.started)
		<-r.continueDump
	}
	if r.dumpErr != nil {
		return r.dumpErr
	}
	_, err := io.WriteString(output, "CREATE TABLE custom_posts (id INT);")
	return err
}

func TestBackupDoesNotReenableSSHDisabledDuringCapture(t *testing.T) {
	runner := &backupRunner{started: make(chan struct{}), continueDump: make(chan struct{})}
	m := backupFixture(t, runner)
	rec, err := m.readRecord("example")
	if err != nil {
		t.Fatal(err)
	}
	rec.SSH = sshRecord{State: "enabled", Port: 2222}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	id := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	if _, err := m.StartBackup("example", id); err != nil {
		t.Fatal(err)
	}
	<-runner.started
	_, disableErr := m.DisableSSH("example")
	close(runner.continueDump)
	m.jobs.Wait()
	if disableErr != nil {
		t.Fatal(disableErr)
	}
	rec, err = m.readRecord("example")
	if err != nil || rec.SSH.State != "disabled" {
		t.Fatalf("SSH state was not preserved: %#v, %v", rec.SSH, err)
	}
	commands := strings.Join(runner.commands, "\n")
	if strings.Contains(commands, "--force-recreate ssh") {
		t.Fatalf("backup re-enabled SSH after revocation: %s", commands)
	}
}

func TestMigrationBackupKeepsWritersStopped(t *testing.T) {
	runner := &backupRunner{}
	m := backupFixture(t, runner)
	rec, err := m.readRecord("example")
	if err != nil {
		t.Fatal(err)
	}
	rec.SSH = sshRecord{State: "enabled", Port: 2222}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	id := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	if _, err := m.StartBackupWithOptions("example", id, true); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	status, err := m.BackupStatus("example", id)
	rec, readErr := m.readRecord("example")
	commands := strings.Join(runner.commands, "\n")
	if err != nil || readErr != nil || status.State != "succeeded" || !status.KeepStopped || rec.Status != "stopped" ||
		!strings.Contains(commands, "rm -s -f ssh") || !strings.Contains(commands, "stop wordpress") ||
		strings.Contains(commands, "up -d --no-deps wordpress") || strings.Contains(commands, "test-db") || strings.Contains(commands, "--force-recreate ssh") {
		t.Fatalf("migration backup was not frozen: %#v %#v %s %v %v", status, rec, commands, err, readErr)
	}
	retry, err := m.StartBackupWithOptions("example", id, true)
	if err != nil || retry.State != "succeeded" || !retry.KeepStopped {
		t.Fatalf("repeated migration backup: %#v %v", retry, err)
	}
	if _, err := m.StartBackup("example", id); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched backup options accepted: %v", err)
	}
}

func TestStoppedBackupTemporarilyReservesCapacity(t *testing.T) {
	runner := &backupRunner{stopped: true}
	m := backupFixture(t, runner)
	rec, err := m.readRecord("example")
	if err != nil {
		t.Fatal(err)
	}
	rec.Environment = "staging"
	rec.Resources = DefaultAllocation("staging")
	rec.Status, rec.ConfirmedStopped = "stopped", true
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	m.hostBudget, _ = rec.Resources.total("staging")
	id := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	if _, err := m.StartBackupWithOptions("example", id, true); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	outcome, err := m.BackupStatus("example", id)
	status, statusErr := m.ResourceStatus()
	total, _ := rec.Resources.total("staging")
	if err != nil || statusErr != nil || outcome.State != "succeeded" || status.Reserved != total ||
		!strings.Contains(strings.Join(runner.commands, "\n"), "up -d --wait mariadb") ||
		strings.Contains(strings.Join(runner.commands, "\n"), "up -d --build") {
		t.Fatalf("stopped backup: %#v %#v %v %v", outcome, status, err, statusErr)
	}
}

func backupFixture(t *testing.T, runner *backupRunner) *Manager {
	t.Helper()
	m := newTestManager(t, runner)
	files := filepath.Join(m.root, "example", "files", "public")
	if err := os.MkdirAll(files, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(files, "wp-config.php"), []byte("site config"), 0600); err != nil {
		t.Fatal(err)
	}
	rec := record{Site: Site{Slug: "example", ThemeSlug: "theme", Environment: "production", URL: "https://example.test", Status: "ready", Resources: DefaultAllocation("production")}, Project: "aeris-example-012345abcdef"}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestBackupPausesWritersExportsAndResumes(t *testing.T) {
	runner := &backupRunner{}
	m := backupFixture(t, runner)
	snapshot := demoTestRuntime(t, m, "a")
	rec, err := m.readRecord("example")
	if err != nil {
		t.Fatal(err)
	}
	rec.Runtime = &runtimeBinding{Release: snapshot, SiteUID: "1234", SiteGID: "1235"}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	id := "11111111-2222-4333-8444-555555555555"
	status, err := m.StartBackup("example", id)
	if err != nil || status.State != "queued" {
		t.Fatalf("start: %#v, %v", status, err)
	}
	m.jobs.Wait()
	file, status, err := m.OpenBackup("example", id)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if status.State != "succeeded" || status.Size <= 0 || len(status.SHA256) != 64 {
		t.Fatalf("unexpected status: %#v", status)
	}
	stage := filepath.Join(t.TempDir(), "stage")
	manifest, err := backup.Extract(file, stage)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.TablePrefix != "custom_" || manifest.Environment != "production" {
		t.Fatalf("manifest lost portable metadata: %#v", manifest)
	}
	if !manifest.RuntimeRecorded || manifest.Runtime == nil || manifest.Runtime.Release.Reference != snapshot.Reference ||
		manifest.Runtime.SiteUID != "1234" || manifest.Runtime.SiteGID != "1235" {
		t.Fatalf("manifest lost the source runtime: %#v", manifest.Runtime)
	}
	dump, err := os.ReadFile(filepath.Join(stage, "database.sql"))
	if err != nil || !strings.Contains(string(dump), "custom_posts") {
		t.Fatalf("dump = %q, %v", dump, err)
	}
	commands := strings.Join(runner.commands, "\n")
	stop := strings.Index(commands, "stop wordpress")
	export := strings.Index(commands, "mariadb-dump")
	resume := strings.Index(commands, "up -d --no-deps wordpress")
	if stop < 0 || export <= stop || resume <= export || strings.Contains(commands, "test-db") {
		t.Fatalf("unexpected command order: %s", commands)
	}
	if !strings.Contains(commands, "--routines --triggers --events") {
		t.Fatal("database export did not include routines, triggers, and events")
	}
	site, err := m.Get("example")
	if err != nil || site.Status != "ready" {
		t.Fatalf("site not resumed: %#v, %v", site, err)
	}
	if err := m.DeleteBackup("example", id); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.OpenBackup("example", id); !errors.Is(err, ErrConflict) {
		t.Fatalf("deleted bundle is still available: %v", err)
	}
	status, err = m.StartBackup("example", id)
	if err != nil || status.State != "deleted" {
		t.Fatalf("deleted operation was resubmitted: %#v, %v", status, err)
	}
}

func TestBackupFailureResumesButRequiresInspection(t *testing.T) {
	runner := &backupRunner{dumpErr: errors.New("dump failed")}
	m := backupFixture(t, runner)
	id := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	if _, err := m.StartBackup("example", id); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	status, err := m.BackupStatus("example", id)
	if err != nil || status.State != "failed" {
		t.Fatalf("status: %#v, %v", status, err)
	}
	if !strings.Contains(strings.Join(runner.commands, "\n"), "up -d --no-deps wordpress") {
		t.Fatal("site services were not resumed after export failure")
	}
	site, err := m.Get("example")
	if err != nil || site.Status != "failed" {
		t.Fatalf("failure not fenced: %#v, %v", site, err)
	}
	if _, _, err := m.OpenBackup("example", id); !errors.Is(err, ErrConflict) {
		t.Fatalf("failed backup was downloadable: %v", err)
	}
}

func TestInterruptedBackupIsFencedAndTemporarySQLRemoved(t *testing.T) {
	m := backupFixture(t, &backupRunner{})
	id := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	op := BackupStatus{OperationID: id, SiteSlug: "example", State: "running", Phase: "packaging"}
	if err := m.writeBackup(op); err != nil {
		t.Fatal(err)
	}
	dump := filepath.Join(m.backupDir("example"), ".database-partial")
	if err := os.WriteFile(dump, []byte("private data"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.recoverBackups(); err != nil {
		t.Fatal(err)
	}
	result, err := m.BackupStatus("example", id)
	if err != nil || result.State != "failed" {
		t.Fatalf("interrupted operation = %#v, %v", result, err)
	}
	if _, err := os.Stat(dump); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private temporary database remains: %v", err)
	}
}
