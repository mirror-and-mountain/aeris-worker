//go:build linux

package sites

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestEditorIdleLinuxPTYInputAndOutputSignal(t *testing.T) {
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Skipf("PTY unavailable: %v", err)
	}
	master := os.NewFile(uintptr(fd), "idle-test-pty-master")
	defer master.Close()
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	number, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/dev/pts/%d", number)
	slave, err := os.OpenFile(path, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer slave.Close()
	termios, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	termios.Lflag &^= unix.ICANON | unix.ECHO
	termios.Cc[unix.VMIN], termios.Cc[unix.VTIME] = 1, 0
	if err := unix.IoctlSetTermios(int(slave.Fd()), unix.TCSETS, termios); err != nil {
		t.Fatal(err)
	}
	sample := func() string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "sh", "-c", editorTerminalSample).CombinedOutput()
		if err != nil {
			t.Fatalf("sample: %v %s", err, out)
		}
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, path+" ") {
				return line
			}
		}
		t.Fatalf("new terminal missing from sample: %s", out)
		return ""
	}
	old := time.Now().Add(-time.Hour)
	for _, direction := range []string{"input", "output"} {
		t.Run(direction, func(t *testing.T) {
			// Advance kernel timestamps without a sleep or the normal tty
			// timestamp coalescing interval.
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
			before := sample()
			writer, reader := master, slave
			if direction == "output" {
				writer, reader = slave, master
			}
			if _, err := writer.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
			if _, err := reader.Read(make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
			if after := sample(); after == before {
				t.Fatalf("terminal %s did not update idle signal", direction)
			}
			before = sample()
			if after := sample(); after != before {
				t.Fatal("sampling itself changed terminal activity")
			}
		})
	}
}
