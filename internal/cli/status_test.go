package cli

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
)

func TestInstalledStatus(t *testing.T) {
	exitError := func(code string) error {
		return exec.Command("sh", "-c", "exit "+code).Run()
	}
	for _, test := range []struct {
		name      string
		serviceOS string
		output    string
		err       error
		running   bool
		state     string
		errorText string
		command   string
		args      string
	}{
		{"systemd active", "linux", "", nil, true, "running", "", "systemctl", "is-active --quiet aeris-worker.service"},
		{"systemd inactive", "linux", "", exitError("3"), false, "", "", "systemctl", "is-active --quiet aeris-worker.service"},
		{"systemd missing", "linux", "", exitError("4"), false, "", "", "systemctl", "is-active --quiet aeris-worker.service"},
		{"systemd error", "linux", "manager unavailable", exitError("1"), false, "", "manager unavailable", "systemctl", "is-active --quiet aeris-worker.service"},
		{"launchd running", "darwin", "service = {\n\tstate = running\n\tpid = 123\n}\n", nil, true, "running", "", "launchctl", "print gui/501/com.mirrorandmountain.aeris-worker"},
		{"launchd waiting", "darwin", "service = {\n\tstate = waiting\n}\n", nil, false, "waiting", "", "launchctl", "print gui/501/com.mirrorandmountain.aeris-worker"},
		{"launchd starting", "darwin", "service = {\n\tstate = xpcproxy\n}\n", nil, false, "xpcproxy", "", "launchctl", "print gui/501/com.mirrorandmountain.aeris-worker"},
		{"launchd missing", "darwin", "", exitError("113"), false, "", "", "launchctl", "print gui/501/com.mirrorandmountain.aeris-worker"},
		{"launchd invalid", "darwin", "unexpected output", nil, false, "", "did not report", "launchctl", "print gui/501/com.mirrorandmountain.aeris-worker"},
		{"launchd error", "darwin", "permission denied", errors.New("failed"), false, "", "permission denied", "launchctl", "print gui/501/com.mirrorandmountain.aeris-worker"},
	} {
		t.Run(test.name, func(t *testing.T) {
			running, state, err := installedStatus(context.Background(), test.serviceOS, "gui/501", func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name != test.command || strings.Join(args, " ") != test.args {
					t.Errorf("command = %s %s, want %s %s", name, strings.Join(args, " "), test.command, test.args)
				}
				return []byte(test.output), test.err
			})
			if running != test.running || state != test.state {
				t.Errorf("status = %v, %q, want %v, %q", running, state, test.running, test.state)
			}
			if test.errorText == "" && err != nil || test.errorText != "" && (err == nil || !strings.Contains(err.Error(), test.errorText)) {
				t.Errorf("error = %v, want %q", err, test.errorText)
			}
		})
	}
}

func TestStatusRejectsUnexpectedArguments(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := Run(context.Background(), []string{"status", "extra"}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "unexpected status argument") {
		t.Fatalf("status = %d, stdout=%q, stderr=%q", code, out.String(), errOut.String())
	}
}
