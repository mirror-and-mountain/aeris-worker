package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/api"
)

func setTestVersion(t *testing.T, value string) {
	t.Helper()
	previous := version
	version = value
	t.Cleanup(func() { version = previous })
}

func TestUpdateStatePersistsPrivateStateAcrossReads(t *testing.T) {
	root := localTestDir(t)
	want := persistedUpdate{State: "succeeded", Version: "v1.2.3"}
	if err := setUpdateState(root, want); err != nil {
		t.Fatal(err)
	}
	got, err := readUpdateState(root)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("state = %#v, want %#v", got, want)
	}
	info, err := os.Stat(filepath.Join(root, updateStateFilename))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("state mode = %o, want 600", info.Mode().Perm())
	}
}

func TestUpdateStateLockRejectsConcurrentWriters(t *testing.T) {
	root := localTestDir(t)
	first, err := acquireUpdateStateLock(root)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if second, err := acquireUpdateStateLock(root); err == nil {
		_ = second.Close()
		t.Fatal("second update state lock unexpectedly succeeded")
	}
}

func TestRequestUpdatePersistsAcceptanceAndRejectsConcurrentRequest(t *testing.T) {
	setTestVersion(t, "v1.2.2-rc.1")
	root := localTestDir(t)
	scheduled := 0
	updater := &installedUpdater{
		paths:         installPaths{root: root, serviceOS: "linux"},
		config:        installationConfig{Version: "v1.2.2-rc.1"},
		prerequisites: func(installationConfig) error { return nil },
		schedule: func(context.Context, installPaths, serviceExecutor) error {
			scheduled++
			return nil
		},
	}
	if err := updater.RequestUpdate("v1.2.3-rc.1"); err != nil {
		t.Fatal(err)
	}
	state, err := readUpdateState(root)
	if err != nil {
		t.Fatal(err)
	}
	if state.State != "accepted" || state.Version != "v1.2.3-rc.1" {
		t.Fatalf("persisted request = %#v", state)
	}
	if scheduled != 1 {
		t.Fatalf("schedule calls = %d, want 1", scheduled)
	}
	if err := updater.RequestUpdate("v1.2.4"); !errors.Is(err, api.ErrUpdateBusy) {
		t.Fatalf("concurrent request error = %v, want busy", err)
	}
	if scheduled != 1 {
		t.Fatalf("busy request scheduled another executor (%d calls)", scheduled)
	}
}

func TestRequestUpdateUnavailableDoesNotAccept(t *testing.T) {
	setTestVersion(t, "v1.2.2")
	root := localTestDir(t)
	updater := &installedUpdater{
		paths:         installPaths{root: root, serviceOS: "linux"},
		config:        installationConfig{Version: "v1.2.2"},
		prerequisites: func(installationConfig) error { return errors.New("Go is unavailable") },
	}
	if err := updater.RequestUpdate("v1.2.3"); !errors.Is(err, api.ErrUpdatesUnavailable) {
		t.Fatalf("request error = %v, want unavailable", err)
	}
	state, err := readUpdateState(root)
	if err != nil {
		t.Fatal(err)
	}
	if state.State != "idle" {
		t.Fatalf("unavailable request persisted state %#v", state)
	}
	if supported, reason := updater.UpdateSupport(); supported || !strings.Contains(reason, "Go is unavailable") {
		t.Fatalf("support = %t, %q", supported, reason)
	}
}

func TestRequestUpdateRejectsNonTagAndSchedulerFailure(t *testing.T) {
	setTestVersion(t, "v1.2.2")
	root := localTestDir(t)
	updater := &installedUpdater{
		paths:         installPaths{root: root, serviceOS: "linux"},
		config:        installationConfig{Version: "v1.2.2"},
		prerequisites: func(installationConfig) error { return nil },
		schedule: func(context.Context, installPaths, serviceExecutor) error {
			return errors.New("service manager unavailable")
		},
	}
	if err := updater.RequestUpdate("main; touch /x"); !errors.Is(err, api.ErrInvalidUpdate) {
		t.Fatalf("branch-like request error = %v", err)
	}
	if err := updater.RequestUpdate("v1.2.3-rc.1"); !errors.Is(err, api.ErrInvalidUpdate) {
		t.Fatalf("stable-to-prerelease request error = %v", err)
	}
	if err := updater.RequestUpdate("v1.2.3"); err == nil {
		t.Fatal("scheduler failure was reported as acceptance")
	}
	state, err := readUpdateState(root)
	if err != nil {
		t.Fatal(err)
	}
	if state.State != "failed" || state.Version != "v1.2.3" {
		t.Fatalf("scheduler failure state = %#v", state)
	}
}

func TestWorkerStartupSchedulesMatchingRunningUpdateWithoutMarkingSuccess(t *testing.T) {
	root := localTestDir(t)
	if err := writeUpdateState(root, persistedUpdate{State: "running", Version: "v1.2.3"}); err != nil {
		t.Fatal(err)
	}
	scheduled := 0
	paths := installPaths{root: root, serviceOS: "linux"}
	err := resumePendingUpdateWith(context.Background(), paths, func(context.Context, installPaths, serviceExecutor) error {
		scheduled++
		return nil
	}, func(context.Context, string, ...string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	state, err := readUpdateState(root)
	if err != nil {
		t.Fatal(err)
	}
	if scheduled != 1 {
		t.Fatalf("recovery schedules = %d, want 1", scheduled)
	}
	if state.State != "running" || state.Version != "v1.2.3" {
		t.Fatalf("worker startup prematurely reported success: %#v", state)
	}
}

func TestWorkerStartupDoesNotInterruptRunningUpdateExecutor(t *testing.T) {
	root := localTestDir(t)
	if err := writeUpdateState(root, persistedUpdate{State: "running", Version: "v1.2.3"}); err != nil {
		t.Fatal(err)
	}
	lock, err := acquireFileLock(filepath.Join(root, ".update-executor.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	scheduled := 0
	err = resumePendingUpdateWith(context.Background(), installPaths{root: root, serviceOS: "linux"},
		func(context.Context, installPaths, serviceExecutor) error {
			scheduled++
			return nil
		}, func(context.Context, string, ...string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if scheduled != 0 {
		t.Fatalf("active update executor was rescheduled %d times", scheduled)
	}
}

func TestScheduleUpdateUsesIndependentSystemService(t *testing.T) {
	var calls [][]string
	fake := func(_ context.Context, name string, args ...string) error {
		calls = append(calls, append([]string{name}, args...))
		return nil
	}
	if err := scheduleUpdateExecutor(context.Background(), installPaths{serviceOS: "linux"}, fake); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || strings.Join(calls[0], " ") != "systemctl start --no-block aeris-worker-update.service" {
		t.Fatalf("update executor launch commands = %#v", calls)
	}
}

func TestSafeUpdateErrorRemovesControlCharactersAndBoundsLength(t *testing.T) {
	got := safeUpdateError("  build\nfailed\x00please retry  ")
	if got != "build failed please retry" {
		t.Fatalf("sanitized error = %q", got)
	}

	if got := safeUpdateError(strings.Repeat("x", 3000)); len(got) != 2048 {
		t.Fatalf("sanitized length = %d, want 2048", len(got))
	}
}

func TestRootServiceGoVersionRequirement(t *testing.T) {
	for _, test := range []struct {
		output string
		valid  bool
	}{
		{"go version go1.21.13 darwin/arm64", false},
		{"go version go1.22.0 linux/amd64", true},
		{"go version go1.27.4 darwin/arm64", true},
		{"unknown output", false},
	} {
		match := goVersionPattern.FindStringSubmatch(test.output)
		err := validateGoVersion(match)
		if (err == nil) != test.valid {
			t.Errorf("validateGoVersion(%q) error = %v, valid %t", test.output, err, test.valid)
		}

	}
}

func TestUnexpectedExecutorLockErrorsAreReported(t *testing.T) {
	var stderr bytes.Buffer
	if status := reportUpdateLockError(&stderr, "update executor lock", errors.New("permission denied")); status != 1 {
		t.Fatalf("unexpected lock error status = %d, want 1", status)
	}
	if !strings.Contains(stderr.String(), "update executor lock: permission denied") {
		t.Fatalf("lock error was not surfaced: %q", stderr.String())
	}
	stderr.Reset()
	if status := reportUpdateLockError(&stderr, "update executor lock", syscall.EWOULDBLOCK); status != 0 {
		t.Fatalf("busy executor lock status = %d, want harmless duplicate exit", status)
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected duplicate lock to be silent, got %q", stderr.String())
	}
}
