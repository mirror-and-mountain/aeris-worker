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
	"time"
)

type emergencyRunner struct {
	mu         sync.Mutex
	commands   []string
	running    bool
	stopped    chan struct{}
	wrongLabel bool
}

func (r *emergencyRunner) Run(_ context.Context, _ string, args, _ []string, out io.Writer) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commands = append(r.commands, strings.Join(args, " "))
	switch args[0] {
	case "ps":
		if !contains(args, "label=com.docker.compose.project=aeris-example-012345abcdef") {
			return errors.New("unexpected container filter")
		}
		if r.running {
			_, _ = io.WriteString(out, "abcdef012345\n")
		}
	case "inspect":
		if r.wrongLabel {
			_, _ = io.WriteString(out, "aeris-other-012345abcdef\n")
		} else {
			_, _ = io.WriteString(out, "aeris-example-012345abcdef\n")
		}
	case "stop":
		if args[len(args)-1] != "abcdef012345" {
			return errors.New("unexpected container")
		}

		r.running = false
		if r.stopped != nil {
			close(r.stopped)
			r.stopped = nil
		}
	default:
		return errors.New("unexpected command")
	}
	return nil
}

func TestEmergencyStopRejectsMismatchedContainerOwnership(t *testing.T) {
	runner := &emergencyRunner{running: true, wrongLabel: true}
	m := newTestManager(t, runner)
	if err := os.MkdirAll(filepath.Join(m.root, "example"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := m.writeRecord(record{Site: Site{Slug: "example", Environment: "production", Status: "ready"}, Project: "aeris-example-012345abcdef"}); err != nil {
		t.Fatal(err)
	}
	if err := m.EmergencyStop("example", "example"); err == nil {
		t.Fatal("mismatched container ownership must remain unconfirmed")
	}
	runner.mu.Lock()
	defer runner.mu.Unlock()
	for _, command := range runner.commands {
		if strings.HasPrefix(command, "stop ") {
			t.Fatalf("unowned container was stopped: %s", command)
		}
	}
}

func TestEmergencyStopDoesNotDependOnRetainedRuntimeFiles(t *testing.T) {
	runner := &emergencyRunner{running: true}
	m := newTestManager(t, runner)
	if err := os.Mkdir(filepath.Join(m.root, "example"), 0700); err != nil {
		t.Fatal(err)
	}
	rec := record{Site: Site{Slug: "example", Environment: "production", Status: "ready"},
		Project: "aeris-example-012345abcdef", Runtime: &runtimeBinding{SiteUID: "33", SiteGID: "33"}}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	if _, err := m.readRecord("example"); err == nil {
		t.Fatal("broken runtime was accepted for normal operations")
	}
	if err := m.EmergencyStop("example", "example"); err != nil || runner.running {
		t.Fatalf("emergency stop could not stop owned containers: %v", err)
	}
}

func TestEmergencyStopCancelsProvisioningBeforeRecordExists(t *testing.T) {
	m := newTestManager(t, &emergencyRunner{})
	op, err := m.emergency.begin(context.Background(), "example")
	if err != nil {
		t.Fatal(err)
	}
	defer m.emergency.finish(op)
	if err := m.EmergencyStop("example", "example"); err == nil {
		t.Fatal("missing ownership must be reported unconfirmed")
	}
	if !errors.Is(op.ctx.Err(), context.Canceled) {
		t.Fatal("provisioning was not cancelled")
	}
	if _, err := m.emergency.begin(context.Background(), "example"); !errors.Is(err, ErrConflict) {
		t.Fatalf("new work was not fenced: %v", err)
	}
}

func TestEmergencyStopSignalsBeforeBusyOperationReleasesMutex(t *testing.T) {
	runner := &emergencyRunner{running: true, stopped: make(chan struct{})}
	stopped := runner.stopped
	m := newTestManager(t, runner)
	if err := os.MkdirAll(filepath.Join(m.root, "example"), 0700); err != nil {
		t.Fatal(err)
	}

	if err := m.writeRecord(record{Site: Site{Slug: "example", Environment: "production", Status: "ready"}, Project: "aeris-example-012345abcdef"}); err != nil {
		t.Fatal(err)
	}
	op, err := m.emergency.begin(context.Background(), "example")
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	result := make(chan error, 1)
	go func() { result <- m.EmergencyStop("example", "example") }()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		m.mu.Unlock()
		m.emergency.finish(op)
		t.Fatal("stop waited for the busy operation lock")
	}
	if !errors.Is(op.ctx.Err(), context.Canceled) {
		t.Fatal("operation was not cancelled")
	}
	m.emergency.finish(op)
	m.mu.Unlock()
	if err := <-result; err == nil || !strings.Contains(err.Error(), "inspect") {
		t.Fatalf("interrupted work must be reported unconfirmed: %v", err)
	}
	if err := m.EmergencyStop("example", "example"); err == nil {
		t.Fatal("repeated stop must not turn uncertainty into confirmation")
	}
	runner.mu.Lock()
	commands := strings.Join(runner.commands, "\n")
	runner.mu.Unlock()
	if strings.Contains(commands, "--volumes") || strings.Contains(commands, " rm ") || strings.Contains(commands, " down ") {
		t.Fatalf("emergency stop included destructive commands: %s", commands)
	}
}

func TestEmergencyInspectionReleaseAndGenerationFence(t *testing.T) {
	runner := &emergencyRunner{running: true}
	m := newTestManager(t, runner)
	if err := os.MkdirAll(filepath.Join(m.root, "example"), 0700); err != nil {
		t.Fatal(err)
	}
	rec := record{Site: Site{Slug: "example", Environment: "production", Status: "ready"}, Project: "aeris-example-012345abcdef"}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := m.EmergencyStop("example", "example"); err != nil {
		t.Fatal(err)
	}
	proof, err := m.InspectEmergency("example")
	if err != nil {
		t.Fatal(err)
	}
	runner.running = true
	if err := m.ReleaseEmergency("example", proof); err == nil {
		t.Fatal("released while owned container was running")
	}
	runner.running = false
	rec, err = m.readRecord("example")
	if err != nil {
		t.Fatal(err)
	}
	rec.Error = "changed"
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := m.ReleaseEmergency("example", proof); err == nil {
		t.Fatal("released with stale metadata proof")
	}
	proof, err = m.InspectEmergency("example")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ReleaseEmergency("example", proof); err != nil {
		t.Fatal(err)
	}
	if err := m.ReleaseEmergency("example", proof); err != nil {
		t.Fatalf("repeated release must be idempotent: %v", err)
	}
	op, err := m.emergency.begin(context.Background(), "example")
	if err != nil {
		t.Fatalf("new work remains fenced: %v", err)
	}
	m.emergency.finish(op)
	if err := m.EmergencyStop("example", "example"); err != nil {
		t.Fatal(err)
	}
	if err := m.ReleaseEmergency("example", proof); err == nil {
		t.Fatal("old proof released a later emergency generation")
	}
}

func TestEmergencyInspectionRejectsActiveOperation(t *testing.T) {
	runner := &emergencyRunner{}
	m := newTestManager(t, runner)
	if err := os.MkdirAll(filepath.Join(m.root, "example"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := m.writeRecord(record{Site: Site{Slug: "example", Environment: "production", Status: "failed"}, Project: "aeris-example-012345abcdef"}); err != nil {
		t.Fatal(err)
	}
	op, err := m.emergency.begin(context.Background(), "example")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.emergency.request("example"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.InspectEmergency("example"); err == nil {
		t.Fatal("active operation must prevent inspection")
	}
	m.emergency.finish(op)
	if _, err := m.InspectEmergency("example"); err != nil {
		t.Fatal(err)
	}
}
