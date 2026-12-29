package sites

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/networkguard"
	"github.com/mirror-and-mountain/aeris-worker/internal/stack"
)

func nativeFixture(t *testing.T) (*Manager, *idleEditorRunner, record) {
	t.Helper()
	runner := &idleEditorRunner{sshIO: "shell 10 20\n"}
	m := newTestManager(t, runner)
	m.editorIdleCancel()
	<-m.editorIdleDone
	<-m.nativeHeartbeatDone
	m.sshBind, m.sshPublicHost = "0.0.0.0", "ssh-origin.example.test"
	rec := editorFixture(t, m)
	return m, runner, rec
}
func TestDevelopmentSSHReconcilesFirewallAndFailsClosed(t *testing.T) {
	m, runner, rec := nativeFixture(t)
	m.sshFirewallActive = true
	m.sshPolicy.Mode = "managed"
	var lists [][]int
	fail := false
	m.applySSHIngress = func(_ context.Context, config networkguard.SSHIngress) error {
		lists = append(lists, append([]int(nil), config.AllowedPorts...))
		if fail {
			return errors.New("firewall unavailable")
		}
		return nil
	}
	status, err := m.ConfigureDevelopmentSSH(rec.Slug, SSHRequest{PublicKeys: []string{testPublicKey(t)}})
	if err != nil || len(lists) != 2 || len(lists[0]) != 0 || len(lists[1]) != 1 || lists[1][0] != status.Port {
		t.Fatalf("firewall did not track enable: %v %v", lists, err)
	}
	fail = true
	m.checkDevelopmentSSHIdle(context.Background(), time.Now)
	status, err = m.DevelopmentSSHStatus(rec.Slug)
	if err != nil || runner.running || status.Available {
		t.Fatalf("listener remained available after firewall failure: %#v %v", status, err)
	}
	fail = false
	status, err = m.DisableDevelopmentSSH(rec.Slug)
	if err != nil || status.Enabled || len(lists[len(lists)-1]) != 0 {
		t.Fatalf("firewall retained disabled access: %v %v", lists, err)
	}
}

func TestNativeSSHPortRangeRejectsOutsidePortsAndFindsFreePort(t *testing.T) {
	m, _, rec := nativeFixture(t)
	m.sshPolicy.PortStart, m.sshPolicy.PortEnd = 52000, 52002
	if _, err := m.ConfigureDevelopmentSSH(rec.Slug, SSHRequest{PublicKeys: []string{testPublicKey(t)}, Port: 51999}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("accepted port outside reserved range: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	if _, err := chooseNativeSSHPort(nil, "127.0.0.1", port, port); err == nil {
		t.Fatal("allocated an occupied port")
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if selected, err := chooseNativeSSHPort(nil, "127.0.0.1", port, port); err != nil || selected != port {
		t.Fatalf("failed to allocate only free port: %d %v", selected, err)
	}
}
func TestDevelopmentSSHIndependentLifecycleAndFence(t *testing.T) {
	m, runner, rec := nativeFixture(t)
	keys := []string{testPublicKey(t), testPublicKey(t)}
	status, err := m.ConfigureDevelopmentSSH(rec.Slug, SSHRequest{PublicKeys: keys})
	if err != nil || !status.Enabled || !status.Available || status.Hostname != m.sshPublicHost ||
		status.Path != "/var/www/html/public" || len(status.Fingerprints) != 2 || status.IdleExpiresAt == nil {
		t.Fatalf("enable: %#v %v", status, err)
	}
	port := status.Port
	if err := m.syncConflictLocked(rec); !errors.Is(err, ErrConflict) {
		t.Fatalf("native access did not fence data operations: %v", err)
	}
	if _, err := m.StartThemeEditor(rec.Slug); err != nil {
		t.Fatalf("browser editor could not open: %v", err)
	}
	if _, err := m.StopThemeEditor(rec.Slug); err != nil || !runner.running {
		t.Fatalf("browser close stopped native SSH: %v", err)
	}
	if _, err := m.StartThemeEditor(rec.Slug); err != nil {
		t.Fatal(err)
	}
	status, err = m.DisableDevelopmentSSH(rec.Slug)
	if err != nil || status.Enabled || runner.running {
		t.Fatalf("disable native SSH: %#v %v", status, err)
	}
	after, err := m.readRecord(rec.Slug)
	if err != nil || after.Editor.State != "ready" {
		t.Fatalf("native disable closed browser editor: %#v %v", after.Editor, err)
	}
	if _, err := os.Stat(filepath.Join(m.root, rec.Slug, "ssh", "user_keys")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("native keys retained: %v", err)
	}
	status, err = m.ConfigureDevelopmentSSH(rec.Slug, SSHRequest{PublicKeys: []string{keys[0]}})
	if err != nil || status.Port != port || len(status.Fingerprints) != 1 {
		t.Fatalf("re-enable/replace: %#v %v", status, err)
	}
}

func TestNativeSSHWorksOutsideDevelopmentWhileEditorStaysDevelopmentOnly(t *testing.T) {
	m, runner, rec := nativeFixture(t)
	rec.Environment = "staging"
	rec.Resources = DefaultAllocation(rec.Environment)
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartThemeEditor(rec.Slug); !errors.Is(err, ErrConflict) {
		t.Fatalf("theme editor opened outside development: %v", err)
	}
	status, err := m.DevelopmentSSHStatus(rec.Slug)
	if err != nil || status.UnavailableReason != nil {
		t.Fatalf("staging SSH status: %#v %v", status, err)
	}
	status, err = m.ConfigureDevelopmentSSH(rec.Slug, SSHRequest{PublicKeys: []string{testPublicKey(t)}})
	if err != nil || !status.Enabled || !status.Available || !runner.running {
		t.Fatalf("staging SSH enable: %#v %v", status, err)
	}
	status, err = m.DisableDevelopmentSSH(rec.Slug)
	if err != nil || status.Enabled || runner.running {
		t.Fatalf("staging SSH disable: %#v %v", status, err)
	}
}

func TestDevelopmentSSHIdleAndRecovery(t *testing.T) {
	m, runner, rec := nativeFixture(t)
	status, err := m.ConfigureDevelopmentSSH(rec.Slug, SSHRequest{PublicKeys: []string{testPublicKey(t)}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	m.checkDevelopmentSSHIdle(context.Background(), func() time.Time { return now })
	runner.idleMu.Lock()
	runner.sshIO = "shell 11 20\n"
	runner.idleMu.Unlock()
	m.checkDevelopmentSSHIdle(context.Background(), func() time.Time { return now.Add(time.Minute) })
	status, err = m.DevelopmentSSHStatus(rec.Slug)
	if err != nil || !status.IdleExpiresAt.Equal(now.Add(time.Minute+editorIdleTimeout)) {
		t.Fatalf("activity did not extend deadline: %#v %v", status, err)
	}
	m.checkDevelopmentSSHIdle(context.Background(), func() time.Time { return now.Add(time.Minute + editorIdleTimeout - editorIdleWarning) })
	if runner.warnings != 1 {
		t.Fatalf("warning count: %d", runner.warnings)
	}
	m.checkDevelopmentSSHIdle(context.Background(), func() time.Time { return now.Add(time.Minute + editorIdleTimeout) })
	status, err = m.DevelopmentSSHStatus(rec.Slug)
	if err != nil || status.Enabled || runner.running {
		t.Fatalf("idle SSH remained active: %#v %v", status, err)
	}
	if _, err := m.ConfigureDevelopmentSSH(rec.Slug, SSHRequest{PublicKeys: []string{testPublicKey(t)}}); err != nil {
		t.Fatal(err)
	}
	if err := m.recoverDevelopmentSSH(); err != nil {
		t.Fatal(err)
	}
	status, err = m.DevelopmentSSHStatus(rec.Slug)
	if err != nil || !status.Enabled || status.Available || status.UnavailableReason == nil || runner.running {
		t.Fatalf("restart did not fence interrupted access: %#v %v", status, err)
	}
	if _, err := m.DisableDevelopmentSSH(rec.Slug); err != nil {
		t.Fatalf("cannot disable interrupted SSH: %v", err)
	}
}

func TestDevelopmentSSHConfigurationAndMount(t *testing.T) {
	m, _, rec := nativeFixture(t)
	for _, cfg := range [][2]string{{"127.0.0.1", "public.example"}, {"0.0.0.0", "localhost"}, {"0.0.0.0", "127.0.0.1"}} {
		m.sshBind, m.sshPublicHost = cfg[0], cfg[1]
		if _, err := m.ConfigureDevelopmentSSH(rec.Slug, SSHRequest{PublicKeys: []string{testPublicKey(t)}}); !errors.Is(err, ErrConflict) {
			t.Fatalf("accepted unreachable settings %v: %v", cfg, err)
		}

	}
	m.sshBind, m.sshPublicHost = "0.0.0.0", "192.168.10.8"
	public := filepath.Join(m.root, rec.Slug, "files", "public")
	if err := os.Rename(public, public+"-real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(public+"-real", public); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ConfigureDevelopmentSSH(rec.Slug, SSHRequest{PublicKeys: []string{testPublicKey(t)}}); !errors.Is(err, ErrConflict) {
		t.Fatalf("symlinked document root accepted: %v", err)
	}
	content, err := os.ReadFile(filepath.Join("..", "..", "deploy", "shared", "compose.native-ssh.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(content)
	for _, required := range []string{"source: ${SITE_WORKSPACE_PATH:?Set SITE_WORKSPACE_PATH}", "target: ${SITE_WORKSPACE_TARGET:?Set SITE_WORKSPACE_TARGET}", "mem_limit: ${AERIS_SSH_MEMORY", "/run/aeris-worker-heartbeat"} {
		if !strings.Contains(text, required) {
			t.Fatalf("native compose missing %s", required)
		}
	}
	if strings.Contains(text, "target: /var/www/html\n") {
		t.Fatal("native SSH mounts project root")
	}
}

func TestDevelopmentSSHMissingTemplateStillAllowsDisable(t *testing.T) {
	m, runner, rec := nativeFixture(t)
	if _, err := m.ConfigureDevelopmentSSH(rec.Slug, SSHRequest{PublicKeys: []string{testPublicKey(t)}}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(stack.Dir(m.root, "meros"), "compose.native-ssh.yaml")); err != nil {
		t.Fatal(err)
	}
	status, err := m.DevelopmentSSHStatus(rec.Slug)
	if err != nil || status.Available || status.UnavailableReason == nil {
		t.Fatalf("missing template not reported: %#v %v", status, err)
	}
	if _, err := m.DisableDevelopmentSSH(rec.Slug); err != nil || runner.running {
		t.Fatalf("missing template prevented revocation: %v", err)
	}
}

func TestEditingStateRecoveredOnManagerRestart(t *testing.T) {
	root, templates := filepath.Join(t.TempDir(), "state"), testTemplates(t)
	runner := &sshRunner{running: true}
	m, err := newManager(context.Background(), root, templates, "podman", runner)
	if err != nil {
		t.Fatal(err)
	}
	rec := editorFixture(t, m)
	t.Setenv("AERIS_EDITOR_LISTEN", "127.0.0.1:0")
	t.Setenv("AERIS_EDITOR_PUBLIC_URL", "")
	if _, err := m.StartEditorGateway(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetThemeEditorOrigin(rec.Slug, "https://restart.example"); err != nil {
		t.Fatal(err)
	}
	rec, _ = m.readRecord(rec.Slug)
	rec.DevelopmentSSH = developmentSSHRecord{State: "enabled", Generation: "before-restart", LastPort: 2222}
	rec.SSH = sshRecord{State: "enabled", Port: 2222}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	// No process-local idle lease remains, as after an abrupt worker exit.
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m, err = newManager(context.Background(), root, templates, "podman", runner)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	rec, err = m.readRecord(rec.Slug)
	if err != nil || rec.EditorOrigin != "https://restart.example" || rec.DevelopmentSSH.State != "failed" || runner.running {
		t.Fatalf("unsafe restart recovery: %#v %v", rec, err)
	}
	if _, err := m.DisableDevelopmentSSH(rec.Slug); err != nil {
		t.Fatalf("failed recovery cannot be disabled: %v", err)
	}
}

func TestDevelopmentSSHStateReportsInterruptedAccess(t *testing.T) {
	for state, want := range map[string]string{"": "disabled", "disabled": "disabled", "enabled": "enabled",
		"updating": "interrupted", "failed": "interrupted", "disabling": "interrupted"} {
		rec := record{DevelopmentSSH: developmentSSHRecord{State: state}}
		if got := developmentSSHState(rec); got != want {
			t.Fatalf("state %q reported %q, want %q", state, got, want)
		}
	}
}

func TestNativeSSHLoopbackRequiresLocalOnlyMode(t *testing.T) {
	cases := []struct {
		local      bool
		bind, host string
		want       bool
	}{
		{false, "127.0.0.1", "127.0.0.1", false},
		{true, "127.0.0.1", "127.0.0.1", true},
		{true, "::1", "::1", true},
		{true, "127.0.0.1", "localhost", false},
		{true, "192.168.1.10", "192.168.1.10", false},
		{false, "192.168.1.10", "192.168.1.10", true},
	}
	for _, tc := range cases {
		m := &Manager{sshLocalOnly: tc.local, sshBind: tc.bind, sshPublicHost: tc.host}
		if got := m.nativeSSHConfigured(); got != tc.want {
			t.Errorf("local=%v bind=%s host=%s: got %v, want %v", tc.local, tc.bind, tc.host, got, tc.want)
		}
	}
}
