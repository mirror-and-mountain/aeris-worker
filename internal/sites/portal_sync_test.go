package sites

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

type portalSyncRunner struct {
	fakeRunner
	stateMu      sync.Mutex
	running      map[string]bool
	sshCalls     int
	failCommand  bool
	failCleanup  bool
	blockBuild   bool
	started      chan struct{}
	release      chan struct{}
	checkCommand func([]string) error
}

func (r *portalSyncRunner) Run(ctx context.Context, engine string, args, env []string, out io.Writer) error {
	if err := r.fakeRunner.Run(ctx, engine, args, env, out); err != nil {
		return err
	}
	if engine == "ssh" {
		r.stateMu.Lock()
		r.sshCalls++
		check, fail, started, release := r.checkCommand, r.failCommand, r.started, r.release
		r.stateMu.Unlock()
		if check != nil {
			if err := check(args); err != nil {
				return err
			}
		}
		if started != nil {
			close(started)
		}
		if release != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
			}
		}
		if fail {
			return errors.New("SECRET COMMAND OUTPUT MUST NEVER ESCAPE")
		}
		return nil
	}
	if !contains(args, "ssh") {
		return nil
	}
	project := ""
	for i := range args {
		if args[i] == "-p" && i+1 < len(args) {
			project = args[i+1]
		}
	}
	r.stateMu.Lock()
	if r.running == nil {
		r.running = map[string]bool{}
	}
	switch {
	case contains(args, "rm"):
		if r.failCleanup && r.sshCalls > 0 {
			r.stateMu.Unlock()
			return errors.New("cleanup failed")
		}
		r.running[project] = false
	case contains(args, "up"):
		if r.blockBuild {
			started := r.started
			r.stateMu.Unlock()
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}
		r.running[project] = true
	case contains(args, "ps") && r.running[project]:
		_, _ = io.WriteString(out, "ssh\n")
	}
	r.stateMu.Unlock()
	return nil
}

func testAutomationIdentity(t *testing.T) (string, string) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	public, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(public))), string(pem.EncodeToMemory(block))
}

func syncTestGroup(t *testing.T, runner *portalSyncRunner) (*Manager, string) {
	t.Helper()
	m := newTestManager(t, runner)
	for _, spec := range []struct{ slug, env, parent string }{
		{"dev", "development", ""}, {"stage", "staging", "dev"}, {"prod", "production", "dev"},
	} {
		if err := os.MkdirAll(filepath.Join(m.root, spec.slug), 0700); err != nil {
			t.Fatal(err)
		}
		rec := record{Site: Site{Slug: spec.slug, Environment: spec.env, SourceSiteSlug: spec.parent, Status: "ready", URL: "http://" + spec.slug},
			Project: "aeris-" + spec.slug + "-123456abcdef"}
		if err := m.writeRecord(rec); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.ConfigureEnvironments("dev", EnvironmentConfigRequest{SyncTemplates: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	public, private := testAutomationIdentity(t)
	if _, err := m.ConfigureAutomationSSH("dev", AutomationSSHRequest{PublicKey: public}); err != nil {
		t.Fatal(err)
	}
	return m, private
}

func syncRequest(private string) EnvironmentSyncRequest {
	return EnvironmentSyncRequest{OperationID: "12345678-1234-4234-8234-123456789abc", Source: "development", Destination: "staging", PrivateKey: private, TemporarySSH: true}
}

func awaitSync(t *testing.T, m *Manager, req EnvironmentSyncRequest) EnvironmentSyncStatus {
	t.Helper()
	m.jobs.Wait()
	status, err := m.EnvironmentSyncStatus("dev", req.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	return status
}

func TestAutomationRotationIsIsolatedAndDoesNotEnableDisabledSSH(t *testing.T) {
	runner := &portalSyncRunner{}
	m, _ := syncTestGroup(t, runner)
	human := testPublicKey(t)
	if _, err := m.ConfigureSSH("dev", SSHRequest{PublicKeys: []string{human}}); err != nil {
		t.Fatal(err)
	}
	public, _ := testAutomationIdentity(t)
	status, err := m.ConfigureAutomationSSH("dev", AutomationSSHRequest{PublicKey: public})
	if err != nil || !status.Enabled || len(status.Fingerprints) != 3 || status.AutomationFingerprint == "" {
		t.Fatalf("automation = %#v %v", status, err)
	}
	if !regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`).MatchString(status.AutomationFingerprint) {
		t.Fatalf("automation fingerprint does not match portal contract: %q", status.AutomationFingerprint)
	}
	managed, err := os.ReadFile(filepath.Join(m.root, "dev", "ssh", "managed_key"))
	if err != nil {
		t.Fatal(err)
	}
	auth, _ := os.ReadFile(filepath.Join(m.root, "dev", "ssh", "authorized_keys"))
	for _, key := range []string{human, strings.TrimSpace(string(managed)), public} {
		if !strings.Contains(string(auth), key) {
			t.Fatal("unrelated key lost on rotation")
		}
	}
	if _, err := m.DisableSSH("dev"); err != nil {
		t.Fatal(err)
	}
	public, _ = testAutomationIdentity(t)
	before := len(runner.args)
	status, err = m.ConfigureAutomationSSH("dev", AutomationSSHRequest{PublicKey: public})
	if err != nil || status.Enabled || status.AutomationFingerprint == "" || len(runner.args) != before {
		t.Fatalf("disabled rotation enabled SSH: %#v %v", status, err)
	}
	got, err := m.AutomationSSHStatus("dev")
	if err != nil || got.AutomationFingerprint != status.AutomationFingerprint {
		t.Fatalf("get automation: %#v %v", got, err)
	}
	status, err = m.ConfigureAutomationSSH("dev", AutomationSSHRequest{PublicKey: public, Enable: true})
	if err != nil || !status.Enabled || len(status.Fingerprints) != 3 {
		t.Fatalf("reenable: %#v %v", status, err)
	}
	replacement := testPublicKey(t)
	regular, err := m.ConfigureSSH("dev", SSHRequest{PublicKeys: []string{replacement}})
	if err != nil || len(regular.Fingerprints) != 3 {
		t.Fatalf("human rotation: %#v %v", regular, err)
	}
	auth, _ = os.ReadFile(filepath.Join(m.root, "dev", "ssh", "authorized_keys"))
	if strings.Contains(string(auth), human) || !strings.Contains(string(auth), public) || !strings.Contains(string(auth), replacement) || !strings.Contains(string(auth), strings.TrimSpace(string(managed))) {
		t.Fatal("human rotation did not preserve automation and managed identities")
	}
}

func TestEnvironmentConfigPreservesDisabledAndStoppedSSH(t *testing.T) {
	runner := &portalSyncRunner{}
	m, _ := syncTestGroup(t, runner)
	for _, slug := range []string{"dev", "stage", "prod"} {
		status, err := m.SSHStatus(slug)
		if err != nil || status.Enabled {
			t.Fatalf("configuration enabled %s: %#v %v", slug, status, err)
		}
	}
	if _, err := m.ConfigureSSH("stage", SSHRequest{PublicKeys: []string{testPublicKey(t)}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Operate("stage", "stop"); err != nil {
		t.Fatal(err)
	}
	before := len(runner.args)
	result, err := m.ConfigureEnvironments("dev", EnvironmentConfigRequest{SyncTemplates: json.RawMessage(`{}`)})
	if err != nil || !result.Configured || len(result.Environments) != 3 {
		t.Fatalf("config: %#v %v", result, err)
	}
	for _, args := range runner.args[before:] {
		if contains(args, "aeris-stage-123456abcdef") && contains(args, "up") {
			t.Fatal("stopped environment started")
		}
		if contains(args, "ssh") && contains(args, "up") {
			t.Fatal("SSH implicitly started")
		}
	}
	status, err := m.SSHStatus("stage")
	if err != nil || status.Enabled {
		t.Fatalf("stopped SSH enabled: %#v %v", status, err)
	}
	rec, _ := m.readRecord("stage")
	if rec.Status != "stopped" || rec.SSH.State != "enabled" || !rec.SyncConfigured {
		t.Fatalf("explicit state lost: %#v", rec)
	}
	public, _ := testAutomationIdentity(t)
	before = len(runner.args)
	automation, err := m.ConfigureAutomationSSH("stage", AutomationSSHRequest{PublicKey: public})
	if err != nil || automation.Enabled || len(runner.args) != before {
		t.Fatalf("stopped rotation started SSH: %#v %v", automation, err)
	}
	auth, err := os.ReadFile(filepath.Join(m.root, "stage", "ssh", "authorized_keys"))
	if err != nil || !strings.Contains(string(auth), public) {
		t.Fatalf("stopped rotation not prepared for explicit restart: %v", err)
	}
}

func TestPortalSyncConsentValidationAndIdempotence(t *testing.T) {
	runner := &portalSyncRunner{}
	m, private := syncTestGroup(t, runner)
	req := syncRequest(private)
	noConsent := req
	noConsent.TemporarySSH = false
	if _, err := m.StartEnvironmentSync("dev", noConsent); !errors.Is(err, ErrConflict) {
		t.Fatalf("missing consent accepted: %v", err)
	}
	wrong := req
	_, wrong.PrivateKey = testAutomationIdentity(t)
	if _, err := m.StartEnvironmentSync("dev", wrong); !errors.Is(err, ErrInvalid) {
		t.Fatalf("wrong key accepted: %v", err)
	}
	if _, err := m.StartEnvironmentSync("stage", req); !errors.Is(err, ErrInvalid) {
		t.Fatalf("child root accepted: %v", err)
	}
	wrong = req
	wrong.Destination = "development"
	if _, err := m.StartEnvironmentSync("dev", wrong); !errors.Is(err, ErrInvalid) {
		t.Fatalf("self sync accepted: %v", err)
	}
	runner.checkCommand = func(args []string) error {
		if args[len(args)-1] != "wp --path=/var/www/html/public meros:env sync development staging --yes" {
			return errors.New("incorrect remote command")
		}
		if !contains(args, "StrictHostKeyChecking=yes") || !contains(args, "IdentitiesOnly=yes") {
			return errors.New("SSH host/identity is not pinned")
		}
		for i, arg := range args {
			if strings.Contains(arg, private) {
				return errors.New("private identity leaked into argv")
			}
			if arg == "-i" {
				info, err := os.Stat(args[i+1])
				if err != nil || info.Mode().Perm() != 0600 || !info.Mode().IsRegular() {
					return errors.New("identity permissions")
				}
				data, err := os.ReadFile(args[i+1])
				if err != nil || string(data) != private {
					return errors.New("missing supplied identity")
				}
			}
		}
		for _, slug := range []string{"dev", "stage"} {
			status, err := m.SSHStatus(slug)
			if err != nil || !status.Enabled {
				return errors.New("SSH endpoint not enabled")
			}
		}
		return nil
	}
	first, err := m.StartEnvironmentSync("dev", req)
	if err != nil || first.State != "queued" {
		t.Fatalf("submit: %#v %v", first, err)
	}
	status := awaitSync(t, m, req)
	if status.State != "succeeded" || !status.SSHRestored || status.Error != nil {
		t.Fatalf("sync failed: %#v", status)
	}
	for _, slug := range []string{"dev", "stage"} {
		sshStatus, err := m.SSHStatus(slug)
		if err != nil || sshStatus.Enabled {
			t.Fatalf("temporary SSH not restored: %#v %v", sshStatus, err)
		}
	}
	for _, suffix := range []string{".key", ".known_hosts"} {
		if _, err := os.Stat(m.syncOperationPath(req.OperationID, suffix)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("ephemeral file retained")
		}
	}
	// No identity is required to retrieve a previous operation's result.
	req.PrivateKey = ""
	again, err := m.StartEnvironmentSync("dev", req)
	if err != nil || !reflect.DeepEqual(status, again) || runner.sshCalls != 1 {
		t.Fatalf("operation reran: %#v %v calls=%d", again, err, runner.sshCalls)
	}
	wrong = req
	wrong.Destination = "production"
	if _, err := m.StartEnvironmentSync("dev", wrong); !errors.Is(err, ErrConflict) {
		t.Fatalf("ID reuse accepted: %v", err)
	}
	if _, err := m.EnvironmentSyncStatus("stage", req.OperationID); !errors.Is(err, ErrNotFound) {
		t.Fatal("cross-root status exposed")
	}
	data, err := os.ReadFile(m.syncOperationPath(req.OperationID, ".json"))
	if err != nil || strings.Contains(string(data), "PRIVATE KEY") {
		t.Fatal("identity persisted in operation record")
	}
}

func TestPortalSyncFailureAndRestorationFailure(t *testing.T) {
	for _, restorationFailure := range []bool{false, true} {
		t.Run(map[bool]string{false: "command", true: "restoration"}[restorationFailure], func(t *testing.T) {
			runner := &portalSyncRunner{failCommand: true, failCleanup: restorationFailure}
			m, private := syncTestGroup(t, runner)
			req := syncRequest(private)
			if _, err := m.StartEnvironmentSync("dev", req); err != nil {
				t.Fatal(err)
			}

			status := awaitSync(t, m, req)
			if status.State != "failed" || status.Error == nil || status.SSHRestored == restorationFailure || strings.Contains(*status.Error, "SECRET") || len(*status.Error) > 256 {
				t.Fatalf("unsafe failure: %#v", status)
			}
			if restorationFailure {
				if _, err := m.Operate("stage", "stop"); !errors.Is(err, ErrConflict) {
					t.Fatalf("uncertain group unblocked: %v", err)
				}
				if _, err := m.RestoreEnvironmentSync("stage", req.OperationID); !errors.Is(err, ErrNotFound) {
					t.Fatalf("cross-root restore accepted: %v", err)
				}
				restored, err := m.RestoreEnvironmentSync("dev", req.OperationID)
				if err != nil || restored.State != "failed" || restored.SSHRestored || runner.sshCalls != 1 {
					t.Fatalf("failed restore: %#v %v", restored, err)
				}
				runner.stateMu.Lock()
				runner.failCleanup = false
				runner.stateMu.Unlock()
				before := len(runner.args)
				restored, err = m.RestoreEnvironmentSync("dev", req.OperationID)
				if err != nil || restored.State != "failed" || !restored.SSHRestored || runner.sshCalls != 1 {
					t.Fatalf("restore reran sync or failed: %#v %v", restored, err)
				}
				for _, args := range runner.args[before:] {
					if contains(args, "up") {
						t.Fatal("restore-only enabled an endpoint")
					}
				}
				before = len(runner.args)
				repeated, err := m.RestoreEnvironmentSync("dev", req.OperationID)
				if err != nil || !reflect.DeepEqual(repeated, restored) || len(runner.args) != before {
					t.Fatalf("restore not idempotent: %#v %v", repeated, err)
				}
				if _, err := m.ConfigureAutomationSSH("dev", AutomationSSHRequest{PublicKey: testPublicKey(t)}); err != nil {
					t.Fatalf("restored group still blocked: %v", err)
				}
			}
		})
	}
}

func TestPortalSyncCancellationAndGroupConflicts(t *testing.T) {
	for _, cancelSlug := range []string{"dev", "stage"} {
		t.Run(cancelSlug, func(t *testing.T) {
			runner := &portalSyncRunner{started: make(chan struct{}), release: make(chan struct{})}
			m, private := syncTestGroup(t, runner)
			// Only staging is temporary; the explicitly enabled source must not
			// be re-enabled if it is the endpoint the user disables.
			rec, _ := m.readRecord("dev")
			if _, err := m.ConfigureAutomationSSH("dev", AutomationSSHRequest{PublicKey: rec.SSH.AutomationKey, Enable: true}); err != nil {
				t.Fatal(err)
			}
			req := syncRequest(private)
			if _, err := m.StartEnvironmentSync("dev", req); err != nil {
				t.Fatal(err)
			}
			select {
			case <-runner.started:
			case <-time.After(5 * time.Second):
				t.Fatal("sync did not start")
			}
			for _, action := range []func() error{
				func() error { _, err := m.Operate("prod", "stop"); return err },
				func() error { _, err := m.RestoreEnvironmentSync("dev", req.OperationID); return err },
				func() error { return m.Purge("stage", "stage") },
				func() error {
					_, err := m.ConfigureSSH("stage", SSHRequest{PublicKeys: []string{testPublicKey(t)}})
					return err
				},
				func() error {
					_, err := m.ConfigureAutomationSSH("dev", AutomationSSHRequest{PublicKey: testPublicKey(t)})
					return err
				},
				func() error {
					_, err := m.ConfigureEnvironments("dev", EnvironmentConfigRequest{SyncTemplates: json.RawMessage(`{}`)})
					return err
				},
				func() error {
					other := req
					other.OperationID = "22345678-1234-4234-8234-123456789abc"
					_, err := m.StartEnvironmentSync("dev", other)
					return err
				},
			} {
				if err := action(); !errors.Is(err, ErrConflict) {
					t.Fatalf("group conflict not blocked: %v", err)
				}
			}
			duplicate, err := m.StartEnvironmentSync("dev", req)
			if err != nil || duplicate.State != "running" {
				t.Fatalf("running duplicate: %#v %v", duplicate, err)
			}
			if _, err := m.DisableSSH(cancelSlug); err != nil {
				t.Fatal(err)
			}
			status := awaitSync(t, m, req)
			if status.State != "failed" || !status.SSHRestored || status.Error == nil || !strings.Contains(*status.Error, "canceled") {
				t.Fatalf("cancel: %#v", status)
			}
			for _, slug := range []string{cancelSlug, "stage"} {
				got, err := m.SSHStatus(slug)
				if err != nil || got.Enabled {
					t.Fatalf("SSH reenabled %s: %#v %v", slug, got, err)
				}
			}
			if cancelSlug == "stage" {
				got, err := m.SSHStatus("dev")
				if err != nil || !got.Enabled {
					t.Fatalf("explicit enabled source not restored: %#v %v", got, err)
				}
			}
		})
	}
}

func TestPortalSyncColdBuildReturnsPromptlyAndCanBeCanceled(t *testing.T) {
	runner := &portalSyncRunner{blockBuild: true, started: make(chan struct{})}
	m, private := syncTestGroup(t, runner)
	req := syncRequest(private)
	returned := make(chan error, 1)
	go func() { _, err := m.StartEnvironmentSync("dev", req); returned <- err }()
	select {
	case err := <-returned:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("submission blocked on image build")
	}
	select {
	case <-runner.started:
	case <-time.After(5 * time.Second):
		t.Fatal("build did not start")
	}
	if _, err := m.DisableSSH("stage"); err != nil {
		t.Fatal(err)
	}
	status := awaitSync(t, m, req)
	if status.State != "failed" || !status.SSHRestored || runner.sshCalls != 0 {
		t.Fatalf("cold build cancellation: %#v", status)
	}
}

func TestPortalSyncInterruptedRecoveryNeverRerunsMutation(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "restored", true: "uncertain"}[fail], func(t *testing.T) {
			runner := &portalSyncRunner{}
			m, private := syncTestGroup(t, runner)
			req := syncRequest(private)
			for _, slug := range []string{"dev", "stage"} {
				rec, _ := m.readRecord(slug)
				if _, err := m.ConfigureAutomationSSH(slug, AutomationSSHRequest{PublicKey: rec.SSH.AutomationKey, Enable: true}); err != nil {
					// Destination does not need the portal first-hop identity.
					if slug != "stage" {
						t.Fatal(err)
					}

					if _, err := m.ConfigureSSH(slug, SSHRequest{PublicKeys: []string{testPublicKey(t)}}); err != nil {
						t.Fatal(err)
					}
				}
			}
			op := portalSyncOperation{EnvironmentSyncStatus: EnvironmentSyncStatus{OperationID: req.OperationID, State: "running"},
				Root: "dev", Source: "development", Destination: "staging", SourceSlug: "dev", DestinationSlug: "stage", Temporary: []string{"dev", "stage"}, SourceTouched: true}
			if err := m.writeSyncOperation(op); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(m.syncOperationPath(req.OperationID, ".key"), []byte(private), 0600); err != nil {
				t.Fatal(err)
			}
			runner.stateMu.Lock()
			runner.failCleanup, runner.sshCalls = fail, 1
			runner.stateMu.Unlock()
			// Invoke the same recovery used by newManager, without releasing
			// the fixture's directory lock to a second manager.
			if err := m.recoverPortalSyncs(); err != nil {
				t.Fatal(err)
			}
			status, err := m.EnvironmentSyncStatus("dev", req.OperationID)
			if err != nil || status.State != "failed" || status.SSHRestored == fail || status.Error == nil || !strings.Contains(*status.Error, "interrupted") {
				t.Fatalf("recovery: %#v %v", status, err)
			}
			if _, err := os.Stat(m.syncOperationPath(req.OperationID, ".key")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("interrupted key retained")
			}
			again, err := m.StartEnvironmentSync("dev", req)
			if err != nil || again.State != "failed" || runner.sshCalls != 1 {
				t.Fatalf("interrupted operation reran: %#v %v", again, err)
			}
		})
	}
}

func TestPortalSyncRestoresOnlyTemporarilyEnabledEndpoints(t *testing.T) {
	for _, destinationEnabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "temporary_destination", true: "explicit_both"}[destinationEnabled], func(t *testing.T) {
			runner := &portalSyncRunner{}
			m, private := syncTestGroup(t, runner)
			rec, _ := m.readRecord("dev")
			if _, err := m.ConfigureAutomationSSH("dev", AutomationSSHRequest{PublicKey: rec.SSH.AutomationKey, Enable: true}); err != nil {
				t.Fatal(err)
			}
			if destinationEnabled {
				if _, err := m.ConfigureSSH("stage", SSHRequest{PublicKeys: []string{testPublicKey(t)}}); err != nil {
					t.Fatal(err)
				}
			}
			req := syncRequest(private)
			req.TemporarySSH = !destinationEnabled
			if _, err := m.StartEnvironmentSync("dev", req); err != nil {
				t.Fatal(err)
			}
			status := awaitSync(t, m, req)
			if status.State != "succeeded" || !status.SSHRestored {
				t.Fatalf("sync: %#v", status)
			}
			for slug, enabled := range map[string]bool{"dev": true, "stage": destinationEnabled, "prod": false} {
				status, err := m.SSHStatus(slug)
				if err != nil || status.Enabled != enabled {
					t.Fatalf("state changed for %s: %#v %v", slug, status, err)
				}
			}
		})
	}
}

func TestManagerStartupRecoversDurablePortalOperation(t *testing.T) {
	runner := &portalSyncRunner{}
	root, templates := filepath.Join(t.TempDir(), "state"), t.TempDir()
	for _, name := range []string{"compose.yaml", "compose.setup.yaml", "compose.dev.yaml", "Dockerfile", "setup.sh", "deny-git.conf"} {
		if err := os.WriteFile(filepath.Join(templates, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	m, err := newManager(context.Background(), root, templates, "docker", runner)
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct{ slug, parent, env string }{{"dev", "", "development"}, {"stage", "dev", "staging"}} {
		if err := os.MkdirAll(filepath.Join(root, spec.slug), 0700); err != nil {
			t.Fatal(err)
		}
		rec := record{Site: Site{Slug: spec.slug, SourceSiteSlug: spec.parent, Environment: spec.env, Status: "ready"}, Project: "aeris-" + spec.slug + "-123456abcdef", SSH: sshRecord{State: "updating", Port: 22222}}
		if err := m.writeRecord(rec); err != nil {
			t.Fatal(err)
		}
	}
	req := syncRequest("")
	op := portalSyncOperation{EnvironmentSyncStatus: EnvironmentSyncStatus{OperationID: req.OperationID, State: "running"},
		Root: "dev", Source: "development", Destination: "staging", SourceSlug: "dev", DestinationSlug: "stage", Temporary: []string{"dev", "stage"}, SourceTouched: true}
	if err := m.writeSyncOperation(op); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.syncOperationPath(req.OperationID, ".key"), []byte("ephemeral private key"), 0600); err != nil {
		t.Fatal(err)
	}
	canceledID := "32345678-1234-4234-8234-123456789abc"
	tombstone, err := m.CancelEnvironmentSync("dev", canceledID, EnvironmentSyncCancelRequest{Source: "development", Destination: "staging"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m, err = newManager(context.Background(), root, templates, "docker", runner)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	got, err := m.EnvironmentSyncStatus("dev", req.OperationID)
	if err != nil || got.State != "failed" || !got.SSHRestored || got.Error == nil {
		t.Fatalf("startup recovery: %#v %v", got, err)
	}
	for _, slug := range []string{"dev", "stage"} {
		rec, err := m.readRecord(slug)
		if err != nil || rec.SSH.State != "disabled" {
			t.Fatalf("startup SSH restore: %#v %v", rec, err)
		}
	}
	if _, err := os.Stat(m.syncOperationPath(req.OperationID, ".key")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("startup left identity behind")
	}
	if _, err := m.StartEnvironmentSync("dev", req); err != nil || runner.sshCalls != 0 {
		t.Fatalf("startup operation reran: %v", err)
	}
	req.OperationID = canceledID
	delayed, err := m.StartEnvironmentSync("dev", req)
	if err != nil || !reflect.DeepEqual(delayed, tombstone) || runner.sshCalls != 0 {
		t.Fatalf("startup lost cancellation fence: %#v %v", delayed, err)
	}
}
