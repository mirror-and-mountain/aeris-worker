package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestRunHelp(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := Run(context.Background(), []string{"help"}, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("Run() exit code = %d, want 0", code)
	}

	if !strings.Contains(stdout.String(), "Usage: aeris <command>") {
		t.Fatalf("Run() help output = %q, want usage", stdout.String())
	}
	for _, text := range []string{"status", "update", "foreground", "background"} {
		if !strings.Contains(stdout.String(), text) {
			t.Errorf("help output missing %q", text)
		}
	}
	if strings.Contains(stdout.String(), "update-executor") {
		t.Fatal("internal update executor should not be listed in user help")
	}
	if stderr.Len() != 0 {
		t.Fatalf("Run() wrote unexpected stderr: %q", stderr.String())
	}
}

func TestRunVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := Run(context.Background(), []string{"version"}, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("Run() exit code = %d, want 0", code)
	}
	if got, want := stdout.String(), "aeris dev\n"; got != want {
		t.Fatalf("Run() version output = %q, want %q", got, want)
	}
	if stderr.Len() != 0 {
		t.Fatalf("Run() wrote unexpected stderr: %q", stderr.String())
	}
}

func TestRunUnknownCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := Run(context.Background(), []string{"unknown"}, &stdout, &stderr)

	if code != 2 {
		t.Fatalf("Run() exit code = %d, want 2", code)
	}

	if !strings.Contains(stderr.String(), `unknown command "unknown"`) {
		t.Fatalf("Run() stderr = %q, want unknown-command error", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("Run() wrote unexpected stdout: %q", stdout.String())
	}
}

func TestDNSProxyRejectsArguments(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"dns-proxy", "unexpected"}, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "takes no arguments") {
		t.Fatalf("unexpected DNS proxy argument was accepted: %d %q", code, stderr.String())
	}
}

func TestServeRequiresToken(t *testing.T) {
	t.Setenv("AERIS_API_TOKEN", "")
	var stdout, stderr bytes.Buffer

	code := Run(context.Background(), []string{"serve"}, &stdout, &stderr)

	if code != 2 || !strings.Contains(stderr.String(), "AERIS_API_TOKEN") {
		t.Fatalf("Run() = %d, stderr = %q; want missing token error", code, stderr.String())
	}

}
