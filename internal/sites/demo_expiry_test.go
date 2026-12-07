package sites

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDemoExpiryStopsAndFencesUntilCleanup(t *testing.T) {
	runner := &emergencyRunner{running: true}
	m := newTestManager(t, runner)
	if err := os.Mkdir(filepath.Join(m.root, "example"), 0700); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(-time.Minute).UTC()
	rec := record{
		Site:           Site{Slug: "example", Environment: "development", Status: "ready"},
		Project:        "aeris-example-012345abcdef",
		ManagedIngress: true,
		Demo:           &demoRecord{ProvisionDeadline: deadline.Add(-time.Hour), ExpiresAt: &deadline},
	}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	m.checkDemoExpiries(context.Background(), time.Now())
	stored, err := m.lifecycleRecord(rec.Slug)
	if err != nil || stored.Status != "stopped" || !stored.ConfirmedStopped || !stored.ManagedIngress {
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
	if err := os.Mkdir(filepath.Join(m.root, "example"), 0700); err != nil {
		t.Fatal(err)
	}
	rec := record{
		Site:    Site{Slug: "example", Environment: "development", Status: "ready"},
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
	runner := &emergencyRunner{running: true, wrongLabel: true}
	m := newTestManager(t, runner)
	if err := os.Mkdir(filepath.Join(m.root, "example"), 0700); err != nil {
		t.Fatal(err)
	}
	rec := record{
		Site:    Site{Slug: "example", Environment: "development", Status: "ready"},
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
	if err != nil || current.Status != "stopped" || !current.ConfirmedStopped {
		t.Fatalf("retry failed: %#v %v", current, err)
	}
}

func TestDemoExpiryRetainsFailedDeletionForRetry(t *testing.T) {
	runner := &emergencyRunner{running: true}
	m := newTestManager(t, runner)
	if err := os.Mkdir(filepath.Join(m.root, "example"), 0700); err != nil {
		t.Fatal(err)
	}
	rec := record{
		Site:    Site{Slug: "example", Environment: "development", Status: "purge_failed"},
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
	if err := os.Mkdir(filepath.Join(m.root, "example"), 0700); err != nil {
		t.Fatal(err)
	}
	rec := record{
		Site:    Site{Slug: "example", Environment: "development", Status: "ready"},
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
	root, templates := filepath.Join(t.TempDir(), "state"), t.TempDir()
	for _, name := range []string{"compose.yaml", "compose.setup.yaml", "compose.dev.yaml", "Dockerfile", "setup.sh", "deny-git.conf"} {
		if err := os.WriteFile(filepath.Join(templates, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	runner := &emergencyRunner{running: true}
	m, err := newManager(context.Background(), root, templates, "docker", runner)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "example"), 0700); err != nil {
		t.Fatal(err)
	}
	rec := record{
		Site:    Site{Slug: "example", Environment: "development", Status: "ready"},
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
		if err == nil && current.Status == "stopped" && current.ConfirmedStopped {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("demo not stopped after worker restart: %#v %v", current, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDemoMetadataUsesDevelopmentServicesWithDemoType(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	rec := record{Site: Site{Environment: "development"}, Demo: &demoRecord{ProvisionDeadline: time.Now().Add(time.Hour)}}
	env := m.environment(rec, Request{})
	for _, expected := range []string{"SITE_ENVIRONMENT=development", "AERIS_ENVIRONMENT_TYPE=demo", "COMPOSE_PROFILES=development"} {
		if !contains(env, expected) {
			t.Fatalf("missing %s from demo environment", expected)
		}
	}
}
