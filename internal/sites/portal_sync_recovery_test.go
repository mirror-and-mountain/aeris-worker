package sites

import (
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestPortalSyncUsesTheSelectedSourceAutomationIdentity(t *testing.T) {
	runner := &portalSyncRunner{}
	m, rootPrivate := syncTestGroup(t, runner)
	public, private := testAutomationIdentity(t)
	if _, err := m.ConfigureAutomationSSH("stage", AutomationSSHRequest{PublicKey: public}); err != nil {
		t.Fatal(err)
	}
	req := syncRequest(rootPrivate)
	req.Source, req.Destination = "staging", "production"
	if _, err := m.StartEnvironmentSync("dev", req); !errors.Is(err, ErrInvalid) {
		t.Fatalf("root identity accepted for staging: %v", err)
	}
	req.PrivateKey = private
	runner.checkCommand = func(args []string) error {
		if args[len(args)-1] != "wp --path=/var/www/html/public meros:env sync staging production --yes" {
			return errors.New("wrong source command")
		}
		return nil
	}
	if _, err := m.StartEnvironmentSync("dev", req); err != nil {
		t.Fatal(err)
	}
	status := awaitSync(t, m, req)
	if status.State != "succeeded" || !status.SSHRestored {
		t.Fatalf("staging first-hop failed: %#v", status)
	}
}

func TestPortalRestoreNeverRestartsAnUncertainExplicitSource(t *testing.T) {
	runner := &portalSyncRunner{failCommand: true, failCleanup: true}
	m, private := syncTestGroup(t, runner)
	rec, _ := m.readRecord("dev")
	if _, err := m.ConfigureAutomationSSH("dev", AutomationSSHRequest{PublicKey: rec.SSH.AutomationKey, Enable: true}); err != nil {
		t.Fatal(err)
	}
	req := syncRequest(private)
	if _, err := m.StartEnvironmentSync("dev", req); err != nil {
		t.Fatal(err)
	}
	status := awaitSync(t, m, req)
	if status.State != "failed" || status.SSHRestored {
		t.Fatalf("source cleanup failure: %#v", status)
	}
	runner.stateMu.Lock()
	runner.failCleanup = false
	runner.stateMu.Unlock()
	before := len(runner.args)
	status, err := m.RestoreEnvironmentSync("dev", req.OperationID)
	if err != nil || status.SSHRestored || status.Error == nil || !strings.Contains(*status.Error, "disable source SSH") {
		t.Fatalf("uncertain source incorrectly declared restored: %#v %v", status, err)
	}
	for _, args := range runner.args[before:] {
		if contains(args, "up") {
			t.Fatal("restore-only restarted explicit source")
		}
	}
	if _, err := m.DisableSSH("dev"); err != nil {
		t.Fatal(err)
	}
	status, err = m.RestoreEnvironmentSync("dev", req.OperationID)
	if err != nil || !status.SSHRestored || status.State != "failed" || runner.sshCalls != 1 {
		t.Fatalf("source recovery reran synchronization: %#v %v", status, err)
	}
}

func TestPortalCancelDurablyFencesDelayedSubmission(t *testing.T) {
	runner := &portalSyncRunner{}
	m, private := syncTestGroup(t, runner)
	req := syncRequest(private)
	deliver := make(chan struct{})
	type submission struct {
		status EnvironmentSyncStatus
		err    error
	}
	delayed := make(chan submission, 1)
	go func() {
		<-deliver
		status, err := m.StartEnvironmentSync("dev", req)
		delayed <- submission{status, err}
	}()
	before := len(runner.args)
	status, err := m.CancelEnvironmentSync("dev", strings.ToUpper(req.OperationID), EnvironmentSyncCancelRequest{Source: req.Source, Destination: req.Destination})
	close(deliver)
	result := <-delayed
	m.jobs.Wait()
	if err != nil || status.State != "failed" || status.Error == nil || *status.Error == "" || !status.SSHRestored {
		t.Fatalf("cancellation tombstone: %#v %v", status, err)
	}
	if result.err != nil || !reflect.DeepEqual(result.status, status) || runner.sshCalls != 0 || len(runner.args) != before {
		t.Fatalf("delayed POST escaped cancellation fence: %#v %v", result.status, result.err)
	}
	info, err := os.Stat(m.syncOperationPath(req.OperationID, ".json"))
	if err != nil || info.Mode().Perm() != 0600 || !info.Mode().IsRegular() {
		t.Fatalf("tombstone not private and durable: %v %v", info, err)
	}
	if err := m.recoverPortalSyncs(); err != nil {
		t.Fatal(err)
	}
	repeated, err := m.CancelEnvironmentSync("dev", req.OperationID, EnvironmentSyncCancelRequest{Source: req.Source, Destination: req.Destination})
	if err != nil || !reflect.DeepEqual(repeated, status) || len(runner.args) != before {
		t.Fatalf("tombstone changed after recovery: %#v %v", repeated, err)
	}
	for _, mismatch := range []struct{ root, source, destination string }{
		{"stage", "development", "staging"},
		{"dev", "development", "production"},
		{"dev", "staging", "production"},
	} {
		if _, err := m.CancelEnvironmentSync(mismatch.root, req.OperationID, EnvironmentSyncCancelRequest{Source: mismatch.source, Destination: mismatch.destination}); !errors.Is(err, ErrConflict) {
			t.Fatalf("cancel mismatch accepted: %#v %v", mismatch, err)
		}
		changed := req
		changed.Source, changed.Destination = mismatch.source, mismatch.destination
		if _, err := m.StartEnvironmentSync(mismatch.root, changed); !errors.Is(err, ErrConflict) {
			t.Fatalf("delayed ID reuse accepted: %v", err)
		}
	}
	// A never-started cancellation must not reserve the logical group.
	rec, _ := m.readRecord("dev")
	if _, err := m.ConfigureAutomationSSH("dev", AutomationSSHRequest{PublicKey: rec.SSH.AutomationKey}); err != nil {
		t.Fatalf("tombstone blocked group: %v", err)
	}
}

func TestPortalCancelActiveOperationRetainsRestorationSemantics(t *testing.T) {
	for _, failCleanup := range []bool{false, true} {
		name := "restored"
		if failCleanup {
			name = "uncertain"
		}
		t.Run(name, func(t *testing.T) {
			runner := &portalSyncRunner{started: make(chan struct{}), release: make(chan struct{}), failCleanup: failCleanup}
			m, private := syncTestGroup(t, runner)
			req := syncRequest(private)
			if _, err := m.StartEnvironmentSync("dev", req); err != nil {
				t.Fatal(err)
			}
			select {
			case <-runner.started:
			case <-time.After(5 * time.Second):
				t.Fatal("native sync did not start")
			}
			payload := EnvironmentSyncCancelRequest{Source: req.Source, Destination: req.Destination}
			if _, err := m.CancelEnvironmentSync("dev", req.OperationID, EnvironmentSyncCancelRequest{Source: "staging", Destination: "development"}); !errors.Is(err, ErrConflict) {
				t.Fatalf("active mismatch accepted: %v", err)
			}
			status, err := m.CancelEnvironmentSync("dev", req.OperationID, payload)
			if err != nil || status.OperationID != req.OperationID {
				t.Fatalf("cancel active: %#v %v", status, err)
			}
			status = awaitSync(t, m, req)
			if status.State != "failed" || status.Error == nil || *status.Error == "" || status.SSHRestored == failCleanup {
				t.Fatalf("active cancellation restoration: %#v", status)
			}
			op, err := m.readSyncOperation(req.OperationID)
			if err != nil || !op.CancelRequested {
				t.Fatalf("cancel intent not durable: %#v %v", op, err)
			}
			delayed, err := m.StartEnvironmentSync("dev", req)
			if err != nil || !reflect.DeepEqual(delayed, status) || runner.sshCalls != 1 {
				t.Fatalf("canceled active operation reran: %#v %v", delayed, err)
			}
			repeated, err := m.CancelEnvironmentSync("dev", req.OperationID, payload)
			if err != nil || !reflect.DeepEqual(repeated, status) {
				t.Fatalf("terminal cancel changed result: %#v %v", repeated, err)
			}
			if failCleanup {
				runner.stateMu.Lock()
				runner.failCleanup = false
				runner.stateMu.Unlock()
				if _, err := m.RestoreEnvironmentSync("dev", req.OperationID); err != nil {
					t.Fatal(err)
				}
			}
			for _, slug := range []string{"dev", "stage"} {
				if _, err := m.DisableSSH(slug); err != nil {
					t.Fatal(err)
				}
				got, err := m.SSHStatus(slug)
				if err != nil || got.Enabled {
					t.Fatalf("final explicit disable did not win: %s %#v %v", slug, got, err)
				}
			}
		})
	}
}
