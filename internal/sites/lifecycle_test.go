package sites

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestRuntimeServiceSelection(t *testing.T) {
	for _, tc := range []struct {
		environment string
		development bool
	}{
		{"", true}, {"development", true}, {"staging", false}, {"production", false},
	} {
		args := runtimeServices(record{Site: Site{Application: "meros", Environment: tc.environment}}, "stop")
		if !contains(args, appService) || contains(args, "test-db") != tc.development {
			t.Fatalf("runtime services for %q: %v", tc.environment, args)
		}
	}
}

func TestInterruptedLifecycleAndDeletionRemainRecoverable(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	req := validRequest(t)
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	for _, step := range []struct{ interrupted, expected string }{
		{"operating", "failed"}, {"purging", "purge_failed"},
	} {
		rec, err := m.readRecord(req.Slug)
		if err != nil {
			t.Fatal(err)
		}
		rec.Status = step.interrupted
		if err := m.writeRecord(rec); err != nil {
			t.Fatal(err)
		}
		if err := m.interruptPending(); err != nil {
			t.Fatal(err)
		}
		site, err := m.Get(req.Slug)
		if err != nil || site.Status != step.expected || site.Error == "" {
			t.Fatalf("interrupted %s = %#v, %v", step.interrupted, site, err)
		}
	}
}

func TestLifecyclePreservesDataUntilExplicitPurge(t *testing.T) {
	runner := &fakeRunner{}
	m := newTestManager(t, runner)
	req := validRequest(t)
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	file := filepath.Join(m.root, req.Slug, "files", "keep.txt")
	if err := os.WriteFile(file, []byte("site data"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.Purge(req.Slug, "incorrect"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unconfirmed purge = %v", err)
	}
	for _, step := range []struct{ action, status string }{
		{"stop", "stopped"}, {"remove", "removed"}, {"start", "ready"},
	} {
		site, err := m.Operate(req.Slug, step.action)
		if err != nil || site.Status != step.status {
			t.Fatalf("%s = %#v, %v", step.action, site, err)
		}
		if _, err := os.Stat(file); err != nil {
			t.Fatalf("%s removed site data: %v", step.action, err)
		}
		if step.action == "remove" && contains(runner.args[len(runner.args)-1], "--volumes") {
			t.Fatal("ordinary removal deletes volumes")
		}
	}
	if err := m.Purge(req.Slug, req.Slug); err != nil {
		t.Fatal(err)
	}
	if !contains(runner.args[len(runner.args)-1], "--volumes") {
		t.Fatal("purge did not request volume removal")
	}
	if _, err := os.Stat(filepath.Join(m.root, req.Slug)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("site directory remains: %v", err)
	}
}

func TestPurgeFailurePreservesFilesAndSupportsRetry(t *testing.T) {
	runner := &fakeRunner{}
	m := newTestManager(t, runner)
	req := validRequest(t)
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	file := filepath.Join(m.root, req.Slug, "files", "keep.txt")
	if err := os.WriteFile(file, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	runner.err = errors.New("compose failed")
	if err := m.Purge(req.Slug, req.Slug); err == nil {
		t.Fatal("failed compose returned success")
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("site files deleted after compose failure: %v", err)
	}
	site, err := m.Get(req.Slug)
	if err != nil || site.Status != "purge_failed" {
		t.Fatalf("site state = %#v, %v", site, err)
	}
	if _, err := m.Operate(req.Slug, "start"); !errors.Is(err, ErrConflict) {
		t.Fatalf("start after failed purge = %v", err)
	}
	runner.err = nil
	if err := m.Purge(req.Slug, req.Slug); err != nil {
		t.Fatalf("retry purge: %v", err)
	}
}

type blockingRunner struct {
	started chan struct{}
	release chan struct{}
}

func (r *blockingRunner) Run(context.Context, string, []string, []string, io.Writer) error {
	select {
	case <-r.started:
	default:
		close(r.started)
		<-r.release
	}
	return nil
}

func TestLifecycleRefusesProvisioningSite(t *testing.T) {
	runner := &blockingRunner{started: make(chan struct{}), release: make(chan struct{})}
	m := newTestManager(t, runner)
	req := validRequest(t)
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	<-runner.started
	defer close(runner.release)
	for _, action := range []string{"start", "stop", "remove"} {
		if _, err := m.Operate(req.Slug, action); !errors.Is(err, ErrConflict) {
			t.Fatalf("%s during provisioning = %v", action, err)
		}
	}
	if err := m.Purge(req.Slug, req.Slug); !errors.Is(err, ErrConflict) {
		t.Fatalf("purge during provisioning = %v", err)
	}
}

func TestLifecycleRejectsSymlinkAndWrongProject(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	req := validRequest(t)
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}

	m.jobs.Wait()
	rec, err := m.readRecord(req.Slug)
	if err != nil {
		t.Fatal(err)
	}
	rec.Project = "another-project"
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := m.Purge(req.Slug, req.Slug); err == nil {
		t.Fatal("purge accepted a different project")
	}
	if err := os.Symlink(filepath.Join(m.root, req.Slug), filepath.Join(m.root, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := m.Purge("linked", "linked"); err == nil {
		t.Fatal("purge accepted a symlink")
	}
}
