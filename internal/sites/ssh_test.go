package sites

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

type sshRunner struct {
	fakeRunner
	running bool
}

func (r *sshRunner) Run(ctx context.Context, engine string, args, env []string, out io.Writer) error {
	if err := r.fakeRunner.Run(ctx, engine, args, env, out); err != nil {
		return err
	}
	if contains(args, "ssh") {
		switch {
		case contains(args, "rm"):
			r.running = false
		case contains(args, "up"):
			r.running = true
		case contains(args, "ps") && r.running:
			_, _ = io.WriteString(out, "ssh\n")
		}
	}
	return nil
}

func testPublicKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

func TestSSHValidationLifecycleAndPersistence(t *testing.T) {
	runner := &sshRunner{}
	m := newTestManager(t, runner)
	req := validRequest(t)
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	key := testPublicKey(t)
	for _, invalid := range [][]string{nil, {"command=\"false\" " + key}, {key + "\n" + key}, {key, key}, {"ssh-ed25519 invalid"}} {
		if _, err := m.ConfigureSSH(req.Slug, SSHRequest{PublicKeys: invalid}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid keys accepted: %v", err)
		}
	}
	if _, err := m.ConfigureSSH(req.Slug, SSHRequest{PublicKeys: []string{key}, Port: req.Port}); !errors.Is(err, ErrExists) {
		t.Fatalf("HTTP port accepted for SSH: %v", err)
	}
	first, err := m.ConfigureSSH(req.Slug, SSHRequest{PublicKeys: []string{key}})
	if err != nil || !first.Enabled || first.Port == req.Port || first.HostKey == "" || len(first.Fingerprints) != 1 {
		t.Fatalf("enable = %#v, %v", first, err)
	}
	conflict := validRequest(t)
	conflict.Slug, conflict.Port = "other", first.Port
	if _, err := m.Create(conflict); !errors.Is(err, ErrExists) {
		t.Fatalf("SSH port reused for HTTP: %v", err)
	}
	if _, err := m.Operate(req.Slug, "stop"); err != nil || runner.running {
		t.Fatalf("stop SSH: %v", err)
	}
	stopped, err := m.SSHStatus(req.Slug)
	if err != nil || stopped.Enabled || stopped.Port != first.Port {
		t.Fatalf("stopped status = %#v, %v", stopped, err)
	}
	if _, err := m.Operate(req.Slug, "start"); err != nil || !runner.running {
		t.Fatalf("restart SSH: %v", err)
	}
	replacement, err := m.ConfigureSSH(req.Slug, SSHRequest{PublicKeys: []string{testPublicKey(t)}, Port: first.Port})
	if err != nil || replacement.HostKey != first.HostKey || replacement.Fingerprints[0] == first.Fingerprints[0] {
		t.Fatalf("replacement = %#v, %v", replacement, err)
	}
	if _, err := m.DisableSSH(req.Slug); err != nil || runner.running {
		t.Fatalf("disable = %v", err)
	}
	if _, err := os.Stat(filepath.Join(m.root, req.Slug, "ssh", "authorized_keys")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("authorized keys remain: %v", err)
	}
	again, err := m.ConfigureSSH(req.Slug, SSHRequest{PublicKeys: []string{key}})
	if err != nil || again.HostKey != first.HostKey {
		t.Fatalf("host key changed: %#v %v", again, err)
	}
	runner.running = false
	if _, err := m.SSHStatus(req.Slug); err == nil {
		t.Fatal("dead sidecar reported enabled")
	}
}

func TestSSHInterruptedOperationFailsClosed(t *testing.T) {
	runner := &sshRunner{}
	m := newTestManager(t, runner)
	req := validRequest(t)
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}

	m.jobs.Wait()
	if _, err := m.ConfigureSSH(req.Slug, SSHRequest{PublicKeys: []string{testPublicKey(t)}}); err != nil {
		t.Fatal(err)
	}
	rec, _ := m.readRecord(req.Slug)
	rec.SSH.State = "updating"
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := m.interruptPending(); err != nil || runner.running {
		t.Fatalf("recovery failed: %v", err)
	}
	if _, err := m.SSHStatus(req.Slug); !errors.Is(err, ErrConflict) {
		t.Fatalf("uncertain status returned success: %v", err)
	}
	if _, err := m.DisableSSH(req.Slug); err != nil {
		t.Fatalf("disable after interruption: %v", err)
	}
}

func TestFailedSSHReplacementRetainsBothPortReservations(t *testing.T) {
	runner := &sshRunner{}
	m := newTestManager(t, runner)
	req := validRequest(t)
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	key := testPublicKey(t)
	status, err := m.ConfigureSSH(req.Slug, SSHRequest{PublicKeys: []string{key}})
	if err != nil {
		t.Fatal(err)
	}
	runner.err = errors.New("stop failed")
	if _, err := m.ConfigureSSH(req.Slug, SSHRequest{PublicKeys: []string{key}}); err == nil {
		t.Fatal("replacement unexpectedly succeeded")
	}
	rec, err := m.readRecord(req.Slug)
	if err != nil || rec.SSH.PreviousPort != status.Port || rec.SSH.Port == status.Port {
		t.Fatalf("uncertain ports = %#v, %v", rec.SSH, err)
	}
	other := validRequest(t)
	other.Slug, other.Port = "other", status.Port
	if _, err := m.Create(other); !errors.Is(err, ErrExists) {
		t.Fatalf("old uncertain SSH port was reused: %v", err)
	}
	runner.err = nil
	if _, err := m.DisableSSH(req.Slug); err != nil {
		t.Fatal(err)
	}
}

func TestSSHPortAllocationReportsMissingBindAddressAsConflict(t *testing.T) {
	// 192.0.2.0/24 is reserved for documentation and is never assigned to a test host.
	if _, err := chooseNativeSSHPort(nil, "192.0.2.1", 49152, 49160); !errors.Is(err, ErrConflict) {
		t.Fatalf("native allocation error = %v, want ErrConflict", err)
	}
	if _, err := chooseSSHPort(nil, "192.0.2.1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("allocation error = %v, want ErrConflict", err)
	}
}
