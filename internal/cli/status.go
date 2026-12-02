package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

func runStatus(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintf(stderr, "Error: unexpected status argument %q\n", args[0])
		return 2
	}
	paths, _, err := loadInstallation()
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	domain := ""
	if paths.serviceOS == "darwin" {
		domain, err = launchDomain()
		if err != nil {
			fmt.Fprintf(stderr, "Error: %v\n", err)
			return 1
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	running, state, err := installedStatus(ctx, paths.serviceOS, domain, func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, name, args...).CombinedOutput()
	})
	if err != nil {
		fmt.Fprintf(stderr, "Error checking Aeris worker service: %v\n", err)
		return 1
	}
	if running {
		fmt.Fprintln(stdout, "Aeris worker service is running.")
		return 0
	}
	if state != "" {
		fmt.Fprintf(stdout, "Aeris worker service is not running (service state: %s).\n", state)
	} else {
		fmt.Fprintln(stdout, "Aeris worker service is not running.")
	}
	return 1
}

func installedStatus(ctx context.Context, serviceOS, domain string, run func(context.Context, string, ...string) ([]byte, error)) (bool, string, error) {
	var name string
	var args []string
	switch serviceOS {
	case "linux":
		name, args = "systemctl", []string{"is-active", "--quiet", workerServiceName + ".service"}
	case "darwin":
		name, args = "launchctl", []string{"print", domain + "/" + workerLaunchLabel}
	default:
		return false, "", fmt.Errorf("unsupported service platform %s", serviceOS)
	}
	output, err := run(ctx, name, args...)
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && ((serviceOS == "linux" && (exitErr.ExitCode() == 3 || exitErr.ExitCode() == 4)) ||
			(serviceOS == "darwin" && exitErr.ExitCode() == 113)) {
			return false, "", nil
		}
		if detail := strings.TrimSpace(string(output)); detail != "" {
			return false, "", fmt.Errorf("%s: %w: %s", name, err, detail)
		}
		return false, "", fmt.Errorf("%s: %w", name, err)
	}
	if serviceOS == "linux" {
		return true, "running", nil
	}
	for _, line := range strings.Split(string(output), "\n") {
		key, value, found := strings.Cut(strings.TrimSpace(line), " = ")
		if found && key == "state" {
			state := strings.TrimSpace(value)
			if state == "" {
				break
			}
			return state == "running", state, nil
		}
	}
	return false, "", errors.New("launchctl did not report a service state")
}
