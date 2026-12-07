package sites

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestEmergencyRegistryCancelsOnlyRelatedOperationsAndPersistsIntent(t *testing.T) {
	r, err := newEmergencyRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, err := r.begin(context.Background(), "alpha", "alpha-staging")
	if err != nil {
		t.Fatal(err)
	}
	linked, err := r.begin(context.Background(), "alpha-staging", "alpha-production")
	if err != nil {
		t.Fatal(err)
	}
	unrelated, err := r.begin(context.Background(), "other")
	if err != nil {
		t.Fatal(err)
	}
	defer r.finish(unrelated)
	done, err := r.request("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if len(done) != 2 || !errors.Is(root.ctx.Err(), context.Canceled) || !errors.Is(linked.ctx.Err(), context.Canceled) {
		t.Fatal("related operations were not cancelled")
	}
	if unrelated.ctx.Err() != nil {
		t.Fatal("unrelated operation was cancelled")
	}
	for _, slug := range []string{"alpha", "alpha-staging", "alpha-production"} {
		if _, err := r.begin(context.Background(), slug); !errors.Is(err, ErrConflict) {
			t.Fatalf("new operation for %s was not fenced: %v", slug, err)
		}
	}
	r.finish(root)
	r.finish(linked)
	for _, ch := range done {
		select {
		case <-ch:
		default:
			t.Fatal("completion not signalled")
		}
	}
	reopened, err := newEmergencyRegistry(r.dir + "/..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.begin(context.Background(), "alpha"); !errors.Is(err, ErrConflict) {
		t.Fatalf("intent did not survive reopening: %v", err)
	}
}

func TestEmergencyRegistryRetainsOrphanedOperationsAcrossRestart(t *testing.T) {
	root := t.TempDir()
	r, err := newEmergencyRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	op, err := r.begin(context.Background(), "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.attach(op, "alpha-staging"); err != nil {
		t.Fatal(err)
	}
	reopened, err := newEmergencyRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{"alpha", "alpha-staging"} {
		if _, err := reopened.begin(context.Background(), slug); !errors.Is(err, ErrConflict) || !reopened.orphaned[slug] {
			t.Fatalf("orphaned operation for %s was not retained: %v", slug, err)
		}
	}
	r.finish(op)
}

func TestEmergencyCancellationDoesNotResumeBackupWriters(t *testing.T) {
	runner := &backupRunner{started: make(chan struct{}), continueDump: make(chan struct{})}
	m := backupFixture(t, runner)
	id := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	if _, err := m.StartBackup("example", id); err != nil {
		t.Fatal(err)
	}
	<-runner.started
	done, err := m.emergency.request("example")
	if err != nil || len(done) != 1 {
		t.Fatalf("request = %v, %v", done, err)
	}
	close(runner.continueDump)
	<-done[0]
	status, err := m.BackupStatus("example", id)
	if err != nil || status.State != "failed" {
		t.Fatalf("cancelled backup = %#v, %v", status, err)
	}
	rec, err := m.readRecord("example")
	if err != nil || rec.Status != "failed" || rec.ConfirmedStopped {
		t.Fatalf("interrupted site = %#v, %v", rec, err)
	}
	runner.mu.Lock()
	commands := strings.Join(runner.commands, "\n")
	runner.mu.Unlock()
	if strings.Contains(commands, "up -d --no-deps") || strings.Contains(commands, "--volumes") {
		t.Fatalf("cancelled backup restarted writers or deleted volumes: %s", commands)
	}
}

func TestEmergencyRegistryDoesNotWaitForManagerMutex(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	op, err := m.emergency.begin(context.Background(), "example")
	if err != nil {
		t.Fatal(err)
	}
	defer m.emergency.finish(op)
	m.mu.Lock()
	defer m.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		_, err := m.emergency.request("example")
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
		if !errors.Is(op.ctx.Err(), context.Canceled) {
			t.Fatal("operation was not cancelled")
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation waited for the manager mutex")
	}
}
