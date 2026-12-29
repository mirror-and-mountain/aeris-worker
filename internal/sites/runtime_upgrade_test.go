package sites

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/runtimerelease"
)

type runtimeUpgradeRunner struct {
	commands         []string
	imported         string
	badMount         bool
	failImport       bool
	managedDNS       bool
	builtRuntime     bool
	failRuntimeBuild bool
}

func (r *runtimeUpgradeRunner) Run(_ context.Context, _ string, args, _ []string, out io.Writer) error {
	command := strings.Join(args, " ")
	r.commands = append(r.commands, command)
	if contains(args, "build") && contains(args, appService) {
		if r.failRuntimeBuild {
			return errors.New("runtime image build failed")
		}
		r.builtRuntime = true
	}
	if r.managedDNS && contains(args, "up") && contains(args, "--wait") && contains(args, databaseService) && !r.builtRuntime {
		return errors.New("DNS proxy runtime image is unavailable")
	}
	if strings.Contains(command, "config get table_prefix") {
		_, err := io.WriteString(out, "custom_\n")
		return err
	}
	return nil
}

func (r *runtimeUpgradeRunner) RunSplit(_ context.Context, _ string, args, env []string, out, _ io.Writer) error {
	command := strings.Join(args, " ")
	r.commands = append(r.commands, command)
	if contains(args, "config") && contains(args, "--format") {
		values := make(map[string]string)
		for _, variable := range env {
			key, value, ok := strings.Cut(variable, "=")
			if ok {
				values[key] = value
			}
		}
		directory := values["SITE_DB_STORAGE"]
		if r.badMount {
			directory = filepath.Join(filepath.Dir(directory), "database")
		}
		mounts := []map[string]any{{"type": "bind", "source": directory, "target": "/var/lib/mysql"}}
		if r.managedDNS {
			mounts = append(mounts, map[string]any{"type": "bind", "source": filepath.Join(filepath.Dir(values["SITE_FILES_PATH"]), "dns.resolv.conf"), "target": "/etc/resolv.conf", "read_only": true})
		}
		return json.NewEncoder(out).Encode(map[string]any{"services": map[string]any{
			databaseService: map[string]any{"image": values["AERIS_DATABASE_IMAGE"], "volumes": mounts},
		}})
	}
	_, err := io.WriteString(out, "CREATE TABLE custom_posts (id INT);")
	return err
}

func (r *runtimeUpgradeRunner) RunInput(_ context.Context, _ string, args, _ []string, input io.Reader, _ io.Writer) error {
	r.commands = append(r.commands, strings.Join(args, " "))
	data, err := io.ReadAll(input)
	r.imported = string(data)
	if r.failImport {
		return errors.New("import failed")
	}
	return err
}

func runtimeUpgradeFixture(t *testing.T, r *runtimeUpgradeRunner) (*Manager, record, runtimeUpgradeJournal) {
	t.Helper()
	m := newTestManager(t, r)
	files := filepath.Join(m.root, "example", "files", "public")
	if err := os.MkdirAll(files, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(files, "wp-config.php"), []byte("site config"), 0600); err != nil {
		t.Fatal(err)
	}
	original := filepath.Join(m.root, "example", "database")
	if err := os.Mkdir(original, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(original, "original"), []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	source, target := retainedTestRuntime(t, m, "a"), retainedTestRuntime(t, m, "c")
	id := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	rec := record{Site: Site{Application: "meros", Slug: "example", ThemeSlug: "theme", Environment: "production",
		URL: "https://example.test", Status: "operating", Resources: DefaultAllocation("production")},
		Project: "aeris-example-012345abcdef", Runtime: &runtimeBinding{Release: source, SiteUID: "33", SiteGID: "33"},
		RuntimeUpgradeID: id, Operation: "runtime-upgrade"}
	j := runtimeUpgradeJournal{RuntimeUpgradeStatus: RuntimeUpgradeStatus{OperationID: id, SiteSlug: rec.Slug,
		State: "queued", Phase: "queued", Reference: target.Reference, Version: target.Manifest.Version, BackupID: id},
		PreviousRuntime: *rec.Runtime, Target: target, DatabaseDirectory: "database-runtime-" + strings.ReplaceAll(id, "-", "")}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := m.writeRuntimeUpgrade(j); err != nil {
		t.Fatal(err)
	}
	return m, rec, j
}

func TestRuntimeUpgradeImportsIntoFreshDatabaseAndFencesFailures(t *testing.T) {
	for _, spec := range []struct {
		name       string
		badMount   bool
		failImport bool
		managedDNS bool
		failBuild  bool
		success    bool
	}{
		{name: "success", success: true},
		{name: "managed DNS", managedDNS: true, success: true},
		{name: "runtime build failure", managedDNS: true, failBuild: true},
		{name: "wrong mount", badMount: true},
		{name: "import failure", failImport: true},
	} {
		t.Run(spec.name, func(t *testing.T) {
			runner := &runtimeUpgradeRunner{badMount: spec.badMount, failImport: spec.failImport, managedDNS: spec.managedDNS, failRuntimeBuild: spec.failBuild}
			m, rec, journal := runtimeUpgradeFixture(t, runner)
			rec.DNSProxyEnabled = spec.managedDNS
			if err := m.writeRecord(rec); err != nil {
				t.Fatal(err)
			}
			m.runRuntimeUpgrade(context.Background(), rec, journal)
			status, err := m.RuntimeUpgrade(rec.Slug, journal.OperationID)
			if err != nil {
				t.Fatal(err)
			}
			current, err := m.readRecord(rec.Slug)
			if err != nil {
				t.Fatal(err)
			}
			original, err := os.ReadFile(filepath.Join(m.root, rec.Slug, "database", "original"))
			if err != nil || string(original) != "untouched" {
				t.Fatalf("original database was changed: %q %v", original, err)
			}
			commands := strings.Join(runner.commands, "\n")
			if spec.success {
				if status.State != "succeeded" || current.RuntimeUpgradeID != "" || current.DatabaseDirectory != journal.DatabaseDirectory ||
					!strings.Contains(runner.imported, "custom_posts") || !strings.Contains(commands, "up -d --wait "+databaseService) {
					t.Fatalf("upgrade did not finish: %+v %+v %s", status, current.Site, commands)
				}
			} else {
				if status.State != "failed" || current.RuntimeUpgradeID != journal.OperationID || current.Status != "failed" {
					t.Fatalf("failed upgrade was not fenced: %+v %+v", status, current.Site)
				}
				if err := m.DeleteBackup(rec.Slug, journal.BackupID); !errors.Is(err, ErrConflict) {
					t.Fatalf("safety backup was not retained: %v", err)
				}
				if (spec.badMount || spec.failBuild) && strings.Contains(commands, "up -d --wait "+databaseService) {
					t.Fatal("database started before its mount and runtime image were ready")
				}
			}
		})
	}
}

func TestRuntimeUpgradeRecoveryWithManagedDNS(t *testing.T) {
	runner := &runtimeUpgradeRunner{badMount: true, managedDNS: true}
	m, rec, j := runtimeUpgradeFixture(t, runner)
	rec.DNSProxyEnabled = true
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	m.runRuntimeUpgrade(context.Background(), rec, j)
	status, err := m.RuntimeUpgrade(rec.Slug, j.OperationID)
	if err != nil || status.State != "failed" {
		t.Fatalf("unsafe mount was not fenced: %+v %v", status, err)
	}
	runner.badMount = false
	recoveryID := "bbbbbbbb-cccc-4ddd-8eee-ffffffffffff"
	if _, err := m.RecoverRuntimeUpgrade(rec.Slug, j.OperationID, recoveryID, true); err != nil {
		t.Fatalf("start managed DNS recovery: %v", err)
	}
	m.jobs.Wait()
	status, err = m.RuntimeUpgrade(rec.Slug, j.OperationID)
	current, readErr := m.readRecord(rec.Slug)
	if err != nil || readErr != nil || status.State != "succeeded" || status.Outcome != "recovered" ||
		current.RuntimeUpgradeID != "" || current.Runtime.Release.Reference != j.PreviousRuntime.Release.Reference {
		t.Fatalf("managed DNS recovery failed: %+v %+v %v %v", status, current.Site, err, readErr)
	}
	original, err := os.ReadFile(filepath.Join(m.root, rec.Slug, "database", "original"))
	if err != nil || string(original) != "untouched" {
		t.Fatalf("original database was changed: %q %v", original, err)
	}
}

func TestRuntimeUpgradeRecoveryBuildFailureKeepsFence(t *testing.T) {
	runner := &runtimeUpgradeRunner{badMount: true, managedDNS: true}
	m, rec, j := runtimeUpgradeFixture(t, runner)
	rec.DNSProxyEnabled = true
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	m.runRuntimeUpgrade(context.Background(), rec, j)
	runner.badMount, runner.failRuntimeBuild = false, true
	recoveryID := "bbbbbbbb-cccc-4ddd-8eee-ffffffffffff"
	if _, err := m.RecoverRuntimeUpgrade(rec.Slug, j.OperationID, recoveryID, true); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	status, err := m.RuntimeUpgrade(rec.Slug, j.OperationID)
	current, readErr := m.readRecord(rec.Slug)
	if err != nil || readErr != nil || status.State != "failed" || current.RuntimeUpgradeID != j.OperationID ||
		current.Status != "failed" || runner.imported != "" || strings.Contains(strings.Join(runner.commands, "\n"), "up -d --wait "+databaseService) {
		t.Fatalf("recovery build failure was not fenced: %+v %+v %v %v", status, current.Site, err, readErr)
	}
}

func TestRuntimeUpgradeRestartRetainsFenceAndMarksJournalFailed(t *testing.T) {
	runner := &runtimeUpgradeRunner{}
	m, rec, j := runtimeUpgradeFixture(t, runner)
	j.State, j.Phase = "running", "importing safety backup"
	if err := m.writeRuntimeUpgrade(j); err != nil {
		t.Fatal(err)
	}

	if err := m.recoverRuntimeUpgrades(); err != nil {
		t.Fatal(err)
	}
	current, err := m.readRecord(rec.Slug)
	if err != nil || current.Status != "failed" || current.RuntimeUpgradeID != j.OperationID {
		t.Fatalf("restart did not retain the environment fence: %+v %v", current.Site, err)
	}
	status, err := m.RuntimeUpgrade(rec.Slug, j.OperationID)
	if err != nil || status.State != "failed" {
		t.Fatalf("restart did not fail the journal: %+v %v", status, err)
	}
}

func TestRuntimeUpgradeRecoveryRestoresBackupIntoAnotherDatabase(t *testing.T) {
	runner := &runtimeUpgradeRunner{failImport: true}
	m, rec, j := runtimeUpgradeFixture(t, runner)
	m.runRuntimeUpgrade(context.Background(), rec, j)
	file := filepath.Join(m.root, rec.Slug, "files", "public", "wp-config.php")
	if err := os.WriteFile(file, []byte("post-backup change"), 0600); err != nil {
		t.Fatal(err)
	}

	recoveryID := "bbbbbbbb-cccc-4ddd-8eee-ffffffffffff"
	if _, err := m.RecoverRuntimeUpgrade(rec.Slug, j.OperationID, recoveryID, false); !errors.Is(err, ErrInvalid) {
		t.Fatalf("recovery without explicit confirmation was accepted: %v", err)
	}
	runner.failImport = false
	status, err := m.RecoverRuntimeUpgrade(rec.Slug, j.OperationID, recoveryID, true)
	if err != nil || status.State != "queued" || status.RecoveryID != recoveryID {
		t.Fatalf("start recovery: %+v %v", status, err)
	}
	encoded, err := json.Marshal(status)
	if err != nil || !strings.Contains(string(encoded), `"recovery_id":"`+recoveryID+`"`) {
		t.Fatalf("recovery ID missing from worker status JSON: %s %v", encoded, err)
	}
	m.jobs.Wait()
	status, err = m.RuntimeUpgrade(rec.Slug, j.OperationID)
	current, readErr := m.readRecord(rec.Slug)
	if err != nil || readErr != nil || status.State != "succeeded" || status.Outcome != "recovered" || status.RecoveryID != recoveryID ||
		current.RuntimeUpgradeID != "" || current.Runtime.Release.Reference != j.PreviousRuntime.Release.Reference ||
		current.DatabaseDirectory != "database-runtime-"+strings.ReplaceAll(recoveryID, "-", "") ||
		len(current.RetainedDatabases) != 2 {
		t.Fatalf("recovery did not retain both generations: %+v %+v %v %v", status, current.Site, err, readErr)
	}
	restored, err := os.ReadFile(file)
	if err != nil || string(restored) != "site config" {
		t.Fatalf("backup files were not restored: %q %v", restored, err)
	}
	previous, err := os.ReadFile(filepath.Join(m.root, rec.Slug, "runtime-previous-"+recoveryID, "public", "wp-config.php"))
	if err != nil || string(previous) != "post-backup change" {
		t.Fatalf("post-backup files were not retained: %q %v", previous, err)
	}
}

func TestRuntimeUpgradeMariaDBSeriesCannotDowngrade(t *testing.T) {
	for _, spec := range []struct {
		source, target string
		allowed        bool
	}{
		{"10.11", "10.11", true},
		{"10.11", "11.4", true},
		{"10.9", "10.11", true},
		{"10.11", "10.9", false},
		{"11.4", "10.11", false},
		{"10.11", "10.011", false},
		{"10", "10.11", false},
		{"0.1", "10.11", false},
	} {
		t.Run(spec.source+"-to-"+spec.target, func(t *testing.T) {
			if got := databaseSeriesAtLeast(spec.source, spec.target); got != spec.allowed {
				t.Fatalf("databaseSeriesAtLeast(%q, %q) = %t, want %t", spec.source, spec.target, got, spec.allowed)
			}
		})
	}
}

func TestRuntimeUpgradeStartReusesOnlyTheApprovedOperation(t *testing.T) {
	runner := &runtimeUpgradeRunner{}
	m, rec, j := runtimeUpgradeFixture(t, runner)

	status, err := m.StartRuntimeUpgrade(context.Background(), rec.Slug, strings.ToUpper(j.OperationID), j.Reference, j.Version)
	if err != nil || status.OperationID != j.OperationID || status.State != j.State {
		t.Fatalf("same operation was not reused: %+v %v", status, err)
	}
	if _, err := m.StartRuntimeUpgrade(context.Background(), rec.Slug, j.OperationID, j.Reference, "v9.0.0"); !errors.Is(err, ErrConflict) {
		t.Fatalf("same operation ID accepted a different version: %v", err)
	}
	if _, err := m.StartRuntimeUpgrade(context.Background(), rec.Slug, j.OperationID, "different-reference", j.Version); !errors.Is(err, ErrConflict) {
		t.Fatalf("same operation ID accepted a different reference: %v", err)
	}
	if len(runner.commands) != 0 {
		t.Fatalf("existing operation unexpectedly started commands: %v", runner.commands)
	}
}

func TestRuntimeUpgradeCanRecoverAfterEmergencyInspection(t *testing.T) {
	runner := &runtimeUpgradeRunner{failImport: true}
	m, rec, j := runtimeUpgradeFixture(t, runner)
	m.runRuntimeUpgrade(context.Background(), rec, j)
	if err := m.EmergencyStop(rec.Slug, rec.Slug); err != nil {
		t.Fatal(err)
	}

	proof, err := m.InspectEmergency(rec.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ReleaseEmergency(rec.Slug, proof); err != nil {
		t.Fatal(err)
	}
	current, err := m.readRecord(rec.Slug)
	if err != nil || current.Status != "failed" || current.RuntimeUpgradeID != j.OperationID {
		t.Fatalf("inspection released the runtime recovery state: %+v %v", current.Site, err)
	}
	runner.failImport = false
	recoveryID := "bbbbbbbb-cccc-4ddd-8eee-ffffffffffff"
	if _, err := m.RecoverRuntimeUpgrade(rec.Slug, j.OperationID, recoveryID, true); err != nil {
		t.Fatalf("recovery could not start after emergency inspection: %v", err)
	}
	m.jobs.Wait()
	status, err := m.RuntimeUpgrade(rec.Slug, j.OperationID)
	if err != nil || status.State != "succeeded" || status.Outcome != "recovered" {
		t.Fatalf("recovery did not complete: %+v %v", status, err)
	}
}

func TestRuntimeUpgradeStartupAndRecoveryWithDamagedTargetSnapshot(t *testing.T) {
	runner := &runtimeUpgradeRunner{failImport: true}
	m, rec, j := runtimeUpgradeFixture(t, runner)
	m.runRuntimeUpgrade(context.Background(), rec, j)
	template := filepath.Join(runtimerelease.TemplatesPath(m.root, j.Target, "meros"), "compose.yaml")
	if err := os.WriteFile(template, []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.readRecord(rec.Slug); err == nil {
		t.Fatal("damaged runtime snapshot was accepted for normal operations")
	}
	if err := m.recoverRuntimeUpgrades(); err != nil {
		t.Fatal(err)
	}
	if err := m.interruptPending(); err != nil {
		t.Fatalf("interrupted operation prevented startup: %v", err)
	}
	if err := m.recoverBackups(); err != nil {
		t.Fatalf("backup recovery prevented startup: %v", err)
	}
	if err := m.recoverEditors(); err != nil {
		t.Fatalf("editor recovery prevented startup: %v", err)
	}
	if _, err := m.listLocked(); err == nil {
		t.Fatal("damaged runtime snapshot was accepted by normal site listing")
	}
	runner.failImport = false
	recoveryID := "bbbbbbbb-cccc-4ddd-8eee-ffffffffffff"
	if _, err := m.RecoverRuntimeUpgrade(rec.Slug, j.OperationID, recoveryID, true); err != nil {
		t.Fatalf("could not recover from the intact previous runtime: %v", err)
	}
	m.jobs.Wait()
	current, err := m.readRecord(rec.Slug)
	if err != nil || current.Status != "ready" || current.Runtime.Release.Reference != j.PreviousRuntime.Release.Reference {
		t.Fatalf("previous runtime was not recovered: %+v %v", current.Site, err)
	}
}
