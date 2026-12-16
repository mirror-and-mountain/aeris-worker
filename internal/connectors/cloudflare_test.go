package connectors

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testTunnel = "12345678-1234-1234-1234-123456789abc"

func testToken(id string) string {
	return base64.StdEncoding.EncodeToString([]byte(`{"a":"account","t":"` + id + `","s":"secret"}`))
}

func fakeCloudflared(t *testing.T, script string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "cloudflared"), []byte("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'cloudflared version test'; exit 0; fi\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	return root
}

func TestAvailableRequiresAWorkingExecutable(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", root)
	manager, err := New(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	if Available() {
		t.Fatal("missing cloudflared was reported as available")
	}
	if manager.Status().Available {
		t.Fatal("connector status reported missing cloudflared as available")
	}
	if _, err := manager.Configure(testTunnel, testToken(testTunnel)); err == nil || !strings.Contains(err.Error(), "install a working cloudflared executable") {
		t.Fatalf("configuration without cloudflared error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "cloudflared"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if manager.Status().Available {
		t.Fatal("connector status reported a nonworking cloudflared command as available")
	}
	if err := os.WriteFile(filepath.Join(root, "cloudflared"), []byte("#!/bin/sh\n[ \"$1\" = \"--version\" ]\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if !manager.Status().Available {
		t.Fatal("connector status reported a working cloudflared executable as unavailable")
	}
}

func TestConnectorOwnsOnlyItsChildAndRestoresDesiredState(t *testing.T) {
	bin := fakeCloudflared(t, "printf '%s\\n' \"$@\" > \"$AERIS_CONNECTOR_TEST_ARGS\"\nexec /bin/sleep 60\n")
	argsFile := filepath.Join(bin, "arguments")
	t.Setenv("AERIS_CONNECTOR_TEST_ARGS", argsFile)
	root := t.TempDir()
	manager, err := New(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	status, err := manager.Configure(testTunnel, testToken(testTunnel))
	if err != nil || !status.Running || !status.Enabled || status.TunnelID != testTunnel {
		t.Fatalf("configure status=%+v err=%v", status, err)
	}
	if _, err := manager.Forget(testTunnel); !errors.Is(err, ErrConflict) {
		t.Fatal("an enabled connector must not be forgotten")
	}
	pid := manager.cmd.Process.Pid
	status, err = manager.Configure(testTunnel, testToken(testTunnel))
	if err != nil || !status.Running || manager.cmd.Process.Pid != pid {
		t.Fatal("repeated configuration of the same running connector must not restart it")
	}
	arguments, err := os.ReadFile(argsFile)
	if err != nil || !strings.Contains(string(arguments), "--token-file\n") || strings.Contains(string(arguments), testToken(testTunnel)) {
		t.Fatal("connector must receive a private token-file path, never a token argument")
	}
	info, err := os.Stat(filepath.Join(root, ".cloudflare-token"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("connector token file is not private")
	}
	if _, err := manager.Stop("22345678-1234-1234-1234-123456789abc"); !errors.Is(err, ErrConflict) || !manager.Status().Running {
		t.Fatal("a different deployment must not stop this connector")
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	restored, err := New(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if !restored.Status().Running {
		t.Fatal("saved enabled connector did not resume")
	}
	status, err = restored.Stop(testTunnel)
	if err != nil || status.Running || status.Enabled {
		t.Fatalf("stop status=%+v err=%v", status, err)
	}
	disabled, err := New(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer disabled.Close()
	if disabled.Status().Running || disabled.Status().Enabled {
		t.Fatal("explicitly stopped connector resumed")
	}
	if _, err := disabled.Forget("22345678-1234-1234-1234-123456789abc"); !errors.Is(err, ErrConflict) {
		t.Fatal("a different deployment must not forget this connector")
	}
	status, err = disabled.Forget(testTunnel)
	if err != nil || status.Enabled || status.Running || status.TunnelID != "" {
		t.Fatalf("forget status=%+v err=%v", status, err)
	}
	if _, err := disabled.Forget(testTunnel); err != nil {
		t.Fatalf("forget should be safe to repeat: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".cloudflare-token")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("forgotten connector credential remains")
	}
}

func TestConnectorRejectsMismatchedTokenAndReportsEarlyExit(t *testing.T) {
	fakeCloudflared(t, "exit 1\n")
	manager, err := New(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	if _, err := manager.Configure(testTunnel, testToken("22345678-1234-1234-1234-123456789abc")); !errors.Is(err, ErrInvalid) {
		t.Fatal("credential for a different tunnel was accepted")
	}
	if _, err := manager.Configure(testTunnel, testToken(testTunnel)); err == nil || manager.Status().Running || manager.Status().Error == "" {
		t.Fatal("early connector exit must be surfaced, not reported as running")
	}
}
