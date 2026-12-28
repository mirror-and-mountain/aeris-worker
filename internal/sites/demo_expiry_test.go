package sites

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type demoExpiryRunner struct {
	emergencyRunner
	failDown  bool
	downCalls int
}

func (r *demoExpiryRunner) Run(ctx context.Context, engine string, args, env []string, out io.Writer) error {
	if len(args) > 0 && args[0] == "compose" && contains(args, "down") {
		if !contains(args, "-p") || !contains(args, "aeris-example-012345abcdef") || !contains(args, "--volumes") {
			return errors.New("unexpected demo teardown")
		}
		r.downCalls++
		if r.failDown {
			return errors.New("simulated teardown failure")
		}
		return nil
	}
	return r.emergencyRunner.Run(ctx, engine, args, env, out)
}

func TestExpiredDemoDestroysDataButRetainsIngressReservation(t *testing.T) {
	runner := &demoExpiryRunner{emergencyRunner: emergencyRunner{running: true}}
	m := newTestManager(t, runner)
	m.demoCancel()
	<-m.demoDone
	m.quota = &fakeQuota{}
	root := filepath.Join(m.root, "example")
	for _, name := range []string{"files", "database", "editor-home", "ssh-home"} {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "demo-data"), []byte("private"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	outside := filepath.Join(m.root, "unrelated-data")
	if err := os.WriteFile(outside, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(-time.Minute).UTC()
	rec := record{Site: Site{Application: "meros", Slug: "example", Environment: "development", Status: "ready", URL: "https://demo.example.test",
		Resources: DefaultAllocation("development")}, Project: "aeris-example-012345abcdef", ManagedIngress: true,
		ManagedIngressHostname: "demo.example.test", Demo: &demoRecord{ProvisionDeadline: deadline.Add(-time.Hour), ExpiresAt: &deadline}}
	rec.Resources.DiskMB, rec.QuotaProjectID, rec.QuotaState = 100, 100, "active"
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	m.checkDemoExpiries(context.Background(), time.Now())
	stored, err := m.lifecycleRecord(rec.Slug)
	if err != nil || stored.Status != "removed" || !stored.ConfirmedStopped || !stored.Demo.DataDestroyed || !stored.ManagedIngress {
		t.Fatalf("expired demo tombstone = %#v, %v", stored, err)
	}
	for _, name := range []string{"files", "database", "editor-home", "ssh-home"} {
		entries, err := os.ReadDir(filepath.Join(root, name))
		if err != nil || len(entries) != 0 {
			t.Fatalf("expired demo %s data remains: %v %v", name, entries, err)
		}
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != "preserve" {
		t.Fatalf("unrelated data changed: %q %v", data, err)
	}
	if err := m.ReleaseManagedIngress(rec.Slug, "demo.example.test", true); err != nil {
		t.Fatal(err)
	}
	if err := m.Purge(rec.Slug, rec.Slug); err != nil {
		t.Fatalf("portal cannot finish cleanup after expiry: %v", err)
	}
}

func TestExpiredDemoRetriesFailedDataDestruction(t *testing.T) {
	runner := &demoExpiryRunner{emergencyRunner: emergencyRunner{running: true}, failDown: true}
	m := newTestManager(t, runner)
	m.demoCancel()
	<-m.demoDone
	dir := filepath.Join(m.root, "example", "files")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "demo-data")
	if err := os.WriteFile(file, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	rec := record{Site: Site{Application: "meros", Slug: "example", Environment: "development", Status: "ready", Resources: DefaultAllocation("development")},
		Project: "aeris-example-012345abcdef", Demo: &demoRecord{ProvisionDeadline: time.Now().Add(-time.Hour)}}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	m.checkDemoExpiries(context.Background(), time.Now())
	stored, err := m.lifecycleRecord(rec.Slug)
	if err != nil || stored.Demo.DataDestroyed || stored.Status != "stopped" {
		t.Fatalf("failed teardown did not remain retryable: %#v %v", stored, err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("file removed after unconfirmed container teardown: %v", err)
	}
	runner.failDown = false
	m.checkDemoExpiries(context.Background(), time.Now())
	stored, err = m.lifecycleRecord(rec.Slug)
	if err != nil || !stored.Demo.DataDestroyed || stored.Status != "removed" {
		t.Fatalf("demo destruction was not retried: %#v %v", stored, err)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("demo data remains after retry: %v", err)
	}
}

func TestExpiredDemoStopsWhenIdentityRegistryIsMissing(t *testing.T) {
	runner := &demoExpiryRunner{emergencyRunner: emergencyRunner{running: true}}
	m := newTestManager(t, runner)
	m.demoCancel()
	<-m.demoDone
	dir := filepath.Join(m.root, "example", "files")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "demo-data")
	if err := os.WriteFile(file, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	m.identities = &siteIdentityRegistry{Start: 540000, End: 540000, Next: 540001, Reservations: map[string]string{"540000": "example"}}
	rec := record{Site: Site{Application: "meros", Slug: "example", Environment: "development", Status: "ready"},
		Project: "aeris-example-012345abcdef", Identity: &siteIdentity{ID: 540000},
		Demo: &demoRecord{ProvisionDeadline: time.Now().Add(-time.Hour)}}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	m.checkDemoExpiries(context.Background(), time.Now())
	if runner.running {
		t.Fatal("expired demo containers remained running")
	}
	if _, err := os.Stat(file); err != nil || runner.downCalls != 0 {
		t.Fatalf("unverified demo data was removed: %v", err)
	}
	intent, err := m.emergency.readIntent(rec.Slug)
	if err != nil || intent == nil || intent.State != "active" {
		t.Fatalf("demo did not retain its emergency fence: %#v %v", intent, err)
	}
}

func TestExpiredDemoRejectsUnsafeDataDirectoryBeforeTeardown(t *testing.T) {
	runner := &demoExpiryRunner{emergencyRunner: emergencyRunner{running: true}}
	m := newTestManager(t, runner)
	m.demoCancel()
	<-m.demoDone
	root := filepath.Join(m.root, "example")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "files")); err != nil {
		t.Fatal(err)
	}
	rec := record{Site: Site{Application: "meros", Slug: "example", Environment: "development", Status: "ready", Resources: DefaultAllocation("development")},
		Project: "aeris-example-012345abcdef", Demo: &demoRecord{ProvisionDeadline: time.Now().Add(-time.Hour)}}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	m.checkDemoExpiries(context.Background(), time.Now())
	if runner.downCalls != 0 {
		t.Fatal("demo teardown ran with an unsafe data directory")
	}
	if data, err := os.ReadFile(filepath.Join(outside, "keep")); err != nil || string(data) != "private" {
		t.Fatalf("outside data changed: %q %v", data, err)
	}
}

func TestExpiredDemoWaitsForActiveOperationsBeforeDestruction(t *testing.T) {
	runner := &demoExpiryRunner{}
	m := newTestManager(t, runner)
	m.demoCancel()
	<-m.demoDone
	if err := os.Mkdir(filepath.Join(m.root, "example"), 0700); err != nil {
		t.Fatal(err)
	}
	rec := record{Site: Site{Application: "meros", Slug: "example", Environment: "development", Status: "stopped", Resources: DefaultAllocation("development")},
		Project: "aeris-example-012345abcdef", ConfirmedStopped: true, Demo: &demoRecord{ProvisionDeadline: time.Now().Add(-time.Hour)}}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	active, err := m.emergency.begin(context.Background(), rec.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.destroyExpiredDemoData(context.Background(), rec.Slug); err == nil || runner.downCalls != 0 {
		t.Fatalf("destruction did not wait for active work: %v", err)
	}
	m.emergency.finish(active)
	if err := m.destroyExpiredDemoData(context.Background(), rec.Slug); err != nil {
		t.Fatalf("destruction did not resume after work stopped: %v", err)
	}
}

func TestDemoExpiryStopsAndFencesUntilCleanup(t *testing.T) {
	runner := &demoExpiryRunner{emergencyRunner: emergencyRunner{running: true}}
	m := newTestManager(t, runner)
	if err := os.Mkdir(filepath.Join(m.root, "example"), 0700); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(-time.Minute).UTC()
	rec := record{
		Site:           Site{Application: "meros", Slug: "example", Environment: "development", Status: "ready"},
		Project:        "aeris-example-012345abcdef",
		ManagedIngress: true,
		Demo:           &demoRecord{ProvisionDeadline: deadline.Add(-time.Hour), ExpiresAt: &deadline},
	}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	m.checkDemoExpiries(context.Background(), time.Now())
	stored, err := m.lifecycleRecord(rec.Slug)
	if err != nil || stored.Status != "removed" || !stored.ConfirmedStopped || !stored.ManagedIngress || !stored.Demo.DataDestroyed {
		t.Fatalf("expired record = %#v, %v", stored, err)
	}
	runner.mu.Lock()
	running := runner.running
	runner.mu.Unlock()
	if running {
		t.Fatal("demo containers are still running")
	}
	if _, err := m.TrackSiteRequest(rec.Slug); !errors.Is(err, ErrConflict) {
		t.Fatalf("expired demo accepted a mutation: %v", err)
	}
	if finish, err := m.TrackSiteCleanup(rec.Slug); err != nil {
		t.Fatalf("cleanup was fenced: %v", err)
	} else {
		finish()
	}
	if _, err := m.Operate(rec.Slug, "start"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expired demo restarted: %v", err)
	}
	if err := m.Purge(rec.Slug, rec.Slug); !errors.Is(err, ErrConflict) {
		t.Fatalf("managed ingress guard was bypassed: %v", err)
	}
}

func TestDemoExpiryUsesReadyDeadlineAndBoundsProvisioning(t *testing.T) {
	now := time.Now().UTC()
	past, future := now.Add(-time.Minute), now.Add(time.Hour)
	for _, tc := range []struct {
		name string
		demo *demoRecord
		want bool
	}{
		{"ordinary site", nil, false},
		{"provisioning in time", &demoRecord{ProvisionDeadline: future}, false},
		{"provisioning timed out", &demoRecord{ProvisionDeadline: past}, true},
		{"ready lifetime replaces provisioning deadline", &demoRecord{ProvisionDeadline: past, ExpiresAt: &future}, false},
		{"ready lifetime expired", &demoRecord{ProvisionDeadline: future, ExpiresAt: &past}, true},
		{"missing deadline fails closed", &demoRecord{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := (record{Demo: tc.demo}).demoExpired(now); got != tc.want {
				t.Fatalf("expired = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestDemoExpiryDoesNotReleaseOperatorEmergency(t *testing.T) {
	runner := &emergencyRunner{running: true}
	m := newTestManager(t, runner)
	m.demoCancel()
	<-m.demoDone
	if err := os.Mkdir(filepath.Join(m.root, "example"), 0700); err != nil {
		t.Fatal(err)
	}
	rec := record{
		Site:    Site{Application: "meros", Slug: "example", Environment: "development", Status: "ready"},
		Project: "aeris-example-012345abcdef",
		Demo:    &demoRecord{ProvisionDeadline: time.Now().Add(-time.Hour)},
	}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	if _, err := m.emergency.request(rec.Slug); err != nil {
		t.Fatal(err)
	}
	before, err := m.emergency.readIntent(rec.Slug)
	if err != nil {
		t.Fatal(err)
	}
	m.checkDemoExpiries(context.Background(), time.Now())
	after, err := m.emergency.readIntent(rec.Slug)
	if err != nil || after == nil || *after != *before || after.State != "active" {
		t.Fatalf("operator emergency fence changed: before=%#v after=%#v err=%v", before, after, err)
	}
	runner.mu.Lock()
	running := runner.running
	runner.mu.Unlock()
	if running {
		t.Fatal("demo containers were not stopped under the existing fence")
	}
}

func TestDemoExpiryRetriesUnconfirmedStop(t *testing.T) {
	runner := &demoExpiryRunner{emergencyRunner: emergencyRunner{running: true, wrongLabel: true}}
	m := newTestManager(t, runner)
	m.demoCancel()
	<-m.demoDone
	if err := os.Mkdir(filepath.Join(m.root, "example"), 0700); err != nil {
		t.Fatal(err)
	}
	rec := record{
		Site:    Site{Application: "meros", Slug: "example", Environment: "development", Status: "ready"},
		Project: "aeris-example-012345abcdef",
		Demo:    &demoRecord{ProvisionDeadline: time.Now().Add(-time.Hour)},
	}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	m.checkDemoExpiries(context.Background(), time.Now())
	if _, err := m.TrackSiteCleanup(rec.Slug); !errors.Is(err, ErrConflict) {
		t.Fatalf("cleanup permitted while stop was unconfirmed: %v", err)
	}
	runner.mu.Lock()
	runner.wrongLabel = false
	runner.mu.Unlock()
	m.checkDemoExpiries(context.Background(), time.Now())
	current, err := m.lifecycleRecord(rec.Slug)
	if err != nil || current.Status != "removed" || !current.ConfirmedStopped || !current.Demo.DataDestroyed {
		t.Fatalf("retry failed: %#v %v", current, err)
	}
}

func TestDemoExpiryRetainsFailedDeletionForRetry(t *testing.T) {
	runner := &demoExpiryRunner{emergencyRunner: emergencyRunner{running: true}, failDown: true}
	m := newTestManager(t, runner)
	m.demoCancel()
	<-m.demoDone
	if err := os.Mkdir(filepath.Join(m.root, "example"), 0700); err != nil {
		t.Fatal(err)
	}
	rec := record{
		Site:    Site{Application: "meros", Slug: "example", Environment: "development", Status: "purge_failed"},
		Project: "aeris-example-012345abcdef",
		Demo:    &demoRecord{ProvisionDeadline: time.Now().Add(-time.Hour)},
	}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	m.checkDemoExpiries(context.Background(), time.Now())
	current, err := m.lifecycleRecord(rec.Slug)
	if err != nil || current.Status != "purge_failed" || !current.ConfirmedStopped {
		t.Fatalf("failed deletion was not retained: %#v %v", current, err)
	}
	if finish, err := m.TrackSiteCleanup(rec.Slug); err != nil {
		t.Fatalf("failed deletion cannot be retried: %v", err)
	} else {
		finish()
	}
}

func TestDemoExpiryRechecksDeadlineBeforeFencing(t *testing.T) {
	runner := &emergencyRunner{running: true}
	m := newTestManager(t, runner)
	m.demoCancel()
	<-m.demoDone
	if err := os.Mkdir(filepath.Join(m.root, "example"), 0700); err != nil {
		t.Fatal(err)
	}
	rec := record{
		Site:    Site{Application: "meros", Slug: "example", Environment: "development", Status: "ready"},
		Project: "aeris-example-012345abcdef",
		Demo:    &demoRecord{ProvisionDeadline: time.Now().Add(time.Hour)},
	}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := m.expireDemo(rec.Slug); err == nil {
		t.Fatal("demo with a future deadline was expired")
	}
	intent, err := m.emergency.readIntent(rec.Slug)
	if err != nil || intent != nil {
		t.Fatalf("unexpected emergency fence: %#v %v", intent, err)
	}
	runner.mu.Lock()
	running := runner.running
	runner.mu.Unlock()
	if !running {
		t.Fatal("demo was stopped despite its future deadline")
	}
}

func TestDemoExpiryRunsAfterWorkerRestart(t *testing.T) {
	root, templates := filepath.Join(t.TempDir(), "state"), testTemplates(t)
	runner := &demoExpiryRunner{emergencyRunner: emergencyRunner{running: true}}
	m, err := newManager(context.Background(), root, templates, "docker", runner)
	if err != nil {
		t.Fatal(err)
	}
	m.demoCancel()
	<-m.demoDone
	if err := os.Mkdir(filepath.Join(root, "example"), 0700); err != nil {
		t.Fatal(err)
	}
	files := filepath.Join(root, "example", "files")
	if err := os.Mkdir(files, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(files, "demo-data"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	rec := record{
		Site:    Site{Application: "meros", Slug: "example", Environment: "development", Status: "ready"},
		Project: "aeris-example-012345abcdef",
		Demo:    &demoRecord{ProvisionDeadline: time.Now().Add(-time.Hour)},
	}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m, err = newManager(context.Background(), root, templates, "docker", runner)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		current, err := m.lifecycleRecord(rec.Slug)
		if err == nil && current.Status == "removed" && current.ConfirmedStopped && current.Demo.DataDestroyed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("demo not stopped after worker restart: %#v %v", current, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(files, "demo-data")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired demo data survived worker restart: %v", err)
	}
}

func TestDemoMetadataUsesDevelopmentServicesWithDemoType(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	rec := record{Site: Site{Application: "meros", Environment: "development"}, Demo: &demoRecord{ProvisionDeadline: time.Now().Add(time.Hour)}}
	env := m.environment(rec, Request{})
	for _, expected := range []string{"SITE_ENVIRONMENT=development", "AERIS_ENVIRONMENT_TYPE=demo", "COMPOSE_PROFILES=development"} {
		if !contains(env, expected) {
			t.Fatalf("missing %s from demo environment", expected)
		}
	}
}
