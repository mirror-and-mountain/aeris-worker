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
	if err := os.WriteFile(filepath.Join(root, "cloudflared"), []byte("#!/bin/sh\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	return root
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
	if err != nil || !status.Running || status.TunnelID != testTunnel {
		t.Fatalf("configure status=%+v err=%v", status, err)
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
	if err != nil || status.Running {
		t.Fatalf("stop status=%+v err=%v", status, err)
	}
	disabled, err := New(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer disabled.Close()
	if disabled.Status().Running {
		t.Fatal("explicitly stopped connector resumed")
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
