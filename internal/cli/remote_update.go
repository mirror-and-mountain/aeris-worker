package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/api"
	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

const updateStateFilename = "update-state.json"

var goVersionPattern = regexp.MustCompile(`^go version go([0-9]+)\.([0-9]+)(?:\.([0-9]+))?`)

type persistedUpdate struct {
	State   string `json:"state"`
	Version string `json:"version,omitempty"`
	Error   string `json:"error,omitempty"`
}

type installedUpdater struct {
	paths         installPaths
	config        installationConfig
	prerequisites func(installationConfig) error
	schedule      func(context.Context, installPaths, serviceExecutor) error
}

type unavailableUpdater struct{}

func (unavailableUpdater) WorkerVersion() string { return version }
func (unavailableUpdater) UpdateSupport() (bool, string) {
	return false, "Updates from the portal require a managed worker installation. Development workers running directly from source are updated from their source checkout."
}
func (unavailableUpdater) UpdateStatus() api.UpdateStatus {
	return api.UpdateStatus{State: "idle"}
}
func (unavailableUpdater) RequestUpdate(string) error {
	return api.ErrUpdatesUnavailable
}

func (u *installedUpdater) WorkerVersion() string {
	return version
}

func (u *installedUpdater) UpdateSupport() (bool, string) {
	if err := u.checkPrerequisites(); err != nil {
		return false, err.Error()
	}
	return true, ""
}

func (u *installedUpdater) UpdateStatus() api.UpdateStatus {
	state, err := readUpdateState(u.paths.root)
	if err != nil {
		message := "Persistent update state could not be read; inspect the worker installation."
		return api.UpdateStatus{State: "failed", Error: &message}
	}
	return api.UpdateStatus{
		State: state.State,
		Version: func() *string {
			if state.Version == "" {
				return nil
			}
			return &state.Version
		}(),
		Error: func() *string {
			if state.Error == "" {
				return nil
			}
			return &state.Error
		}(),
	}
}

func (u *installedUpdater) RequestUpdate(tag string) error {
	if !releaseTagPattern.MatchString(tag) {
		return fmt.Errorf("%w: use a fixed semantic release tag such as v1.2.3", api.ErrInvalidUpdate)
	}
	if isPrereleaseVersion(tag) && !isPrereleaseVersion(u.config.Version) {
		return fmt.Errorf("%w: prerelease updates are allowed only when the installed worker is already on a prerelease", api.ErrInvalidUpdate)
	}
	if tag == version {
		return fmt.Errorf("%w: Aeris %s is already running", api.ErrUpdateBusy, tag)
	}
	if err := u.checkPrerequisites(); err != nil {
		return fmt.Errorf("%w: %v", api.ErrUpdatesUnavailable, err)
	}
	lock, err := acquireUpdateStateLock(u.paths.root)
	if err != nil {
		return fmt.Errorf("%w: cannot reserve update state: %v", api.ErrUpdateBusy, err)
	}
	state, err := readUpdateState(u.paths.root)
	if err != nil {
		_ = lock.Close()
		return fmt.Errorf("read prior update state: %w", err)
	}
	if state.State == "accepted" || state.State == "running" {
		_ = lock.Close()
		return api.ErrUpdateBusy
	}
	if err := writeUpdateState(u.paths.root, persistedUpdate{State: "accepted", Version: tag}); err != nil {
		_ = lock.Close()
		return fmt.Errorf("persist update request: %w", err)
	}
	if err := lock.Close(); err != nil {
		return fmt.Errorf("release update state lock: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	schedule := u.schedule
	if schedule == nil {
		schedule = scheduleUpdateExecutor
	}
	if err := schedule(ctx, u.paths, execService); err != nil {
		_ = setUpdateFailure(u.paths.root, tag, "Update was accepted but could not be scheduled; inspect the service manager.")
		return fmt.Errorf("schedule update executor: %w", err)
	}
	return nil
}

func isPrereleaseVersion(tag string) bool {
	versionCore, _, _ := strings.Cut(tag, "+")
	return strings.Contains(versionCore, "-")
}

func (u *installedUpdater) checkPrerequisites() error {
	if !releaseTagPattern.MatchString(u.WorkerVersion()) || u.WorkerVersion() != u.config.Version {
		return errors.New("remote updates are unavailable: the installed binary and configured semantic version do not match")
	}
	if u.prerequisites != nil {
		return u.prerequisites(u.config)
	}
	if err := updatePrerequisites(u.config); err != nil {
		return err
	}
	if u.paths.updateService != "" {
		expected, err := renderUpdateService(u.paths, u.config)
		if err != nil {
			return fmt.Errorf("remote updates are unavailable: %w", err)
		}
		info, err := os.Lstat(u.paths.updateService)
		if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("remote updates are unavailable: the independent update service is missing; reinstall the worker service")
		}
		current, err := os.ReadFile(u.paths.updateService)
		if err != nil || string(current) != expected {
			return errors.New("remote updates are unavailable: the independent update service was changed; reinstall the worker service")
		}
	}
	return nil
}

func acquireUpdateStateLock(root string) (*os.File, error) {
	return acquireFileLock(filepath.Join(root, ".update-state.lock"))
}

func acquireFileLock(path string) (*os.File, error) {
	lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	info, err := lock.Stat()
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	pathInfo, err := os.Lstat(path)
	if err != nil || !pathInfo.Mode().IsRegular() || pathInfo.Mode()&os.ModeSymlink != 0 ||
		pathInfo.Mode().Perm()&0077 != 0 || !os.SameFile(info, pathInfo) {
		_ = lock.Close()
		if err != nil {
			return nil, err
		}
		return nil, errors.New("update lock must be a private regular file")
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lock.Close()
		return nil, err
	}
	return lock, nil
}

func updateLockBusy(err error) bool {
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
}

func reportUpdateLockError(stderr io.Writer, name string, err error) int {
	if updateLockBusy(err) {
		return 0
	}
	fmt.Fprintf(stderr, "Error acquiring %s: %v\n", name, err)
	return 1
}

func readUpdateState(root string) (persistedUpdate, error) {
	path := filepath.Join(root, updateStateFilename)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return persistedUpdate{State: "idle"}, nil
	}
	if err != nil {
		return persistedUpdate{}, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return persistedUpdate{}, errors.New("update state must be a private regular file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return persistedUpdate{}, err
	}
	var state persistedUpdate
	if err := json.Unmarshal(data, &state); err != nil {
		return persistedUpdate{}, fmt.Errorf("decode update state: %w", err)
	}
	switch state.State {
	case "idle", "accepted", "running", "succeeded", "failed":
	default:
		return persistedUpdate{}, errors.New("update state contains an unsupported state")
	}
	if state.State == "idle" {
		return persistedUpdate{State: "idle"}, nil
	}
	if state.State != "failed" && !releaseTagPattern.MatchString(state.Version) {
		return persistedUpdate{}, errors.New("update state contains an invalid version")
	}
	state.Error = safeUpdateError(state.Error)
	return state, nil
}

func writeUpdateState(root string, state persistedUpdate) error {
	if state.State != "failed" {
		state.Error = ""
	}
	state.Error = safeUpdateError(state.Error)
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	file, err := os.CreateTemp(root, ".update-state-")
	if err != nil {
		return err
	}
	path := file.Name()
	defer os.Remove(path)
	if err := file.Chmod(0600); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(path, filepath.Join(root, updateStateFilename)); err != nil {
		return err
	}
	directory, err := os.Open(root)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

func safeUpdateError(message string) string {
	message = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\t' {
			return ' '
		}
		return r
	}, message)), " ")
	if len(message) > 2048 {
		message = message[:2048]
	}
	return message
}

func updatePrerequisites(config installationConfig) error {
	gitPath, err := findServiceExecutable("git", config.Path)
	if err != nil {
		return errors.New("remote updates are unavailable: install Git in the worker service PATH")
	}
	goPath, err := findServiceExecutable("go", config.Path)
	if err != nil {
		return errors.New("remote updates are unavailable: install Go 1.22 or later in the worker service PATH")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	git := exec.CommandContext(ctx, gitPath, "--version")
	git.Env = remoteUpdateEnvironment(config)
	gitOutput, err := git.CombinedOutput()
	if err != nil {
		return fmt.Errorf("remote updates are unavailable: run `git --version` as the worker service account: %s", strings.TrimSpace(string(gitOutput)))
	}
	command := exec.CommandContext(ctx, goPath, "version")
	command.Env = serviceEnvironment(config)
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("remote updates are unavailable: run `go version` as the worker service account (%s): %s", goPath, strings.TrimSpace(string(output)))
	}
	match := goVersionPattern.FindStringSubmatch(strings.TrimSpace(string(output)))
	return validateGoVersion(match)
}

func validateGoVersion(match []string) error {
	if len(match) < 3 {
		return errors.New("remote updates are unavailable: could not determine the worker service Go version")
	}
	major, _ := strconv.Atoi(match[1])
	minor, _ := strconv.Atoi(match[2])
	if major < 1 || (major == 1 && minor < 22) {
		return fmt.Errorf("remote updates are unavailable: Go 1.22 or later is required; worker service has Go %s", match[1]+"."+match[2])
	}
	return nil
}

func remoteUpdateEnvironment(config installationConfig) []string {
	return []string{
		"PATH=" + config.Path,
		"HOME=" + config.Home,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GOTOOLCHAIN=auto",
		"CGO_ENABLED=0",
		"GOOS=" + runtime.GOOS,
		"GOARCH=" + runtime.GOARCH,
	}
}

func scheduleUpdateExecutor(ctx context.Context, paths installPaths, run serviceExecutor) error {
	switch paths.serviceOS {
	case "linux":
		if err := runServiceCommand(ctx, paths, run, "systemctl", "start", "--no-block", workerUpdateServiceName+".service"); err != nil {
			return fmt.Errorf("start independent update service: %w", err)
		}
		return nil
	case "darwin":
		domain, err := launchDomain()
		if err != nil {
			return err
		}
		label := domain + "/" + workerUpdateLaunchLabel
		loaded, err := launchdJobLoaded(ctx, paths, run, label)
		if err != nil {
			return err
		}
		if !loaded {
			if err := runServiceCommand(ctx, paths, run, "launchctl", "bootstrap", domain, paths.updateService); err != nil {
				return fmt.Errorf("load independent update daemon: %w", err)
			}
		}
		if err := runServiceCommand(ctx, paths, run, "launchctl", "kickstart", label); err != nil {
			return fmt.Errorf("start independent update daemon: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("remote updates are unsupported on %s", paths.serviceOS)
	}
}

func setUpdateFailure(root, tag, message string) error {
	lock, err := acquireUpdateStateLock(root)
	if err != nil {
		return err
	}
	defer lock.Close()
	return writeUpdateState(root, persistedUpdate{State: "failed", Version: tag, Error: message})
}

func reserveNoActiveUpdate(root string) (*os.File, error) {
	lock, err := acquireUpdateStateLock(root)
	if err != nil {
		return nil, fmt.Errorf("reserve update state: %w", err)
	}
	state, err := readUpdateState(root)
	if err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("read update state: %w", err)
	}
	if state.State == "accepted" || state.State == "running" {
		_ = lock.Close()
		return nil, fmt.Errorf("update %s is %s", state.Version, state.State)
	}
	return lock, nil
}

func runUpdateExecutor(ctx context.Context, args []string, stdout, stderr io.Writer) (exitCode int) {
	if len(args) != 0 {
		fmt.Fprintf(stderr, "Error: unexpected update-executor argument %q\n", args[0])
		return 2
	}
	if err := requireRoot("remote update"); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	paths, config, err := loadInstallation()
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	if config.Home == "" {
		config.Home, err = serviceHome()
		if err != nil {
			fmt.Fprintf(stderr, "Error: configuring service home: %v\n", err)
			return 1
		}
	}
	_ = os.Setenv("PATH", config.Path)
	_ = os.Setenv("HOME", config.Home)
	executorLock, err := acquireFileLock(filepath.Join(paths.root, ".update-executor.lock"))
	if err != nil {
		return reportUpdateLockError(stderr, "update executor lock", err)
	}
	defer func() {
		if err := executorLock.Close(); err != nil {
			fmt.Fprintf(stderr, "Error releasing update executor lock: %v\n", err)
			if exitCode == 0 {
				exitCode = 1
			}
		}
	}()
	lock, err := acquireUpdateStateLock(paths.root)
	if err != nil {
		return reportUpdateLockError(stderr, "update state lock", err)
	}
	state, err := readUpdateState(paths.root)
	if err != nil {
		_ = lock.Close()
		fmt.Fprintf(stderr, "Error reading remote update state: %v\n", err)
		return 1
	}
	if state.State == "idle" || state.State == "succeeded" || state.State == "failed" {
		_ = lock.Close()
		return 0
	}
	if state.State != "accepted" && state.State != "running" {
		_ = lock.Close()
		return 1
	}
	tag := state.Version
	if err := writeUpdateState(paths.root, persistedUpdate{State: "running", Version: tag}); err != nil {
		_ = lock.Close()
		fmt.Fprintf(stderr, "Error recording remote update start: %v\n", err)
		return 1
	}
	if err := lock.Close(); err != nil {
		return 1
	}

	success := false
	failure := "Remote update failed; inspect the worker update service logs."
	defer func() {
		if !success {
			_ = setUpdateFailure(paths.root, tag, failure)
		}
	}()
	if !releaseTagPattern.MatchString(tag) {
		failure = "Remote update request contained an invalid source tag."
		return 1
	}
	if err := updatePrerequisites(config); err != nil {
		failure = err.Error()
		return 1
	}
	if config.Version == tag {
		if version != tag {
			failure = "Installation configuration already names the requested version, but the update runner is an older binary."
			return 1
		}
		if err := serviceStart(ctx, paths, execService); err != nil {
			failure = safeUpdateError(err.Error())
			return 1
		}
		if err := waitForWorker(ctx, paths, config, 30*time.Second); err != nil {
			failure = safeUpdateError(err.Error())
			return 1
		}
		if err := waitForInstalledVersion(ctx, filepath.Join(paths.root, "aeris"), tag, 10*time.Second); err != nil {
			failure = safeUpdateError(err.Error())
			return 1
		}
		if err := setUpdateState(paths.root, persistedUpdate{State: "succeeded", Version: tag}); err != nil {
			failure = "Requested version is running, but persistent success state could not be recorded."
			return 1
		}
		success = true
		fmt.Fprintf(stdout, "Recovered completed update to Aeris %s.\n", tag)
		return 0
	}
	if err := executeRemoteUpdate(ctx, paths, config, tag); err != nil {
		failure = safeUpdateError(err.Error())
		fmt.Fprintf(stderr, "Error updating Aeris to %s: %s\n", tag, failure)
		return 1
	}
	if err := setUpdateState(paths.root, persistedUpdate{State: "succeeded", Version: tag}); err != nil {
		failure = "Updated worker is running, but persistent success state could not be recorded."
		fmt.Fprintf(stderr, "Error recording update outcome: %v\n", err)
		return 1
	}
	success = true
	fmt.Fprintf(stdout, "Remote update to Aeris %s completed successfully.\n", tag)
	return 0
}

func setUpdateState(root string, state persistedUpdate) error {
	lock, err := acquireUpdateStateLock(root)
	if err != nil {
		return err
	}
	defer lock.Close()
	return writeUpdateState(root, state)
}

func resumePendingUpdate(ctx context.Context, paths installPaths) error {
	return resumePendingUpdateWith(ctx, paths, scheduleUpdateExecutor, execService)
}

func resumePendingUpdateWith(ctx context.Context, paths installPaths, schedule func(context.Context, installPaths, serviceExecutor) error, run serviceExecutor) error {
	state, err := readUpdateState(paths.root)
	if err != nil {
		return err
	}
	if state.State != "accepted" && state.State != "running" {
		return nil
	}
	lock, err := acquireFileLock(filepath.Join(paths.root, ".update-executor.lock"))
	if err != nil {
		if updateLockBusy(err) {
			return nil
		}
		return fmt.Errorf("inspect update executor lock: %w", err)
	}
	if err := lock.Close(); err != nil {
		return fmt.Errorf("release update executor lock: %w", err)
	}
	return schedule(ctx, paths, run)
}

func executeRemoteUpdate(ctx context.Context, paths installPaths, previous installationConfig, tag string) (returnErr error) {
	stopped := false
	restarted := false
	defer func() {
		if stopped && !restarted {
			startErr := serviceStart(context.Background(), paths, execService)
			if startErr == nil {
				startErr = waitForWorker(context.Background(), paths, previous, 20*time.Second)
			}
			returnErr = errors.Join(returnErr, startErr)
		}
	}()
	if err := serviceStop(ctx, paths, execService); err != nil {
		return fmt.Errorf("stop worker service before update: %w", err)
	}
	stopped = true
	dataLock, err := sites.AcquireWorkerDataLock(previous.DataDir)
	if err != nil {
		return fmt.Errorf("reserve worker data after service shutdown: %w", err)
	}
	next := previous
	next.Version = tag
	update, buildErr := buildTaggedRelease(ctx, paths.root, tag, next)
	if closeErr := dataLock.Close(); closeErr != nil {
		buildErr = errors.Join(buildErr, fmt.Errorf("release worker data lock: %w", closeErr))
	}
	if buildErr != nil {
		return fmt.Errorf("build and stage source tag %s: %w", tag, buildErr)
	}
	startErr := serviceStart(ctx, paths, execService)
	if startErr == nil {
		startErr = waitForWorker(ctx, paths, next, 30*time.Second)
	}
	if startErr == nil {
		startErr = waitForInstalledVersion(ctx, filepath.Join(paths.root, "aeris"), tag, 10*time.Second)
	}
	if startErr != nil {
		_ = serviceStop(context.Background(), paths, execService)
		rollbackErr := update.Rollback()
		if rollbackErr == nil {
			_ = update.Finalize()
			restartErr := serviceStart(context.Background(), paths, execService)
			if restartErr == nil {
				restartErr = waitForWorker(context.Background(), paths, previous, 20*time.Second)
			}
			restarted = restartErr == nil
			return errors.Join(fmt.Errorf("updated worker failed readiness; previous installation was restored: %w", startErr), restartErr)
		}
		restarted = true
		return fmt.Errorf("updated worker failed readiness: %w; rollback failed, recovery files retained at %s: %v", startErr, update.workspace, rollbackErr)
	}
	restarted = true
	if err := update.Finalize(); err != nil {
		return fmt.Errorf("updated worker is running, but rollback cleanup failed: %w", err)
	}
	return nil
}

func waitForInstalledVersion(ctx context.Context, executable, tag string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		command := exec.CommandContext(ctx, executable, "version")
		output, err := command.CombinedOutput()
		if err == nil && strings.TrimSpace(string(output)) == "aeris "+tag {
			return nil
		}
		if err != nil {
			lastErr = err
		} else {
			lastErr = fmt.Errorf("installed binary reports %q, want aeris %s", strings.TrimSpace(string(output)), tag)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return fmt.Errorf("new worker binary did not report version %s: %w", tag, lastErr)
}
