package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

type installationResources struct {
	sites.ServiceLimit
	MaxEnvironments       int64                       `json:"max_environments,omitempty"`
	EnvironmentTypeLimits sites.EnvironmentTypeLimits `json:"environment_type_limits,omitempty"`
	HostingSizePolicy     sites.HostingSizePolicy     `json:"hosting_size_policy,omitempty"`
}

func (r installationResources) validate() error {
	if r.CPUMillis <= 0 || r.MemoryMB <= 0 {
		return errors.New("CPU and memory budgets must be positive integers")
	}
	if r.MaxEnvironments < 0 || r.MaxEnvironments > 1000000 {
		return errors.New("maximum environments must be between 0 and 1000000")
	}
	if err := r.EnvironmentTypeLimits.Validate(); err != nil {
		return err
	}
	return r.HostingSizePolicy.Validate()
}

func inspectInstallationCapacity(ctx context.Context, config installationConfig) (sites.HostCapacity, error) {
	executable, err := findServiceExecutable(config.Engine, config.Path)
	if err != nil {
		return sites.HostCapacity{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, executable, "info", "--format", "{{json .}}")
	command.Env = serviceEnvironment(config)
	output, err := command.CombinedOutput()
	if err != nil {
		return sites.HostCapacity{}, fmt.Errorf("inspect container host in worker service environment: %w", err)
	}
	return sites.InspectHostCapacity(output)
}

func selectInstallationResources(input io.Reader, output io.Writer, host sites.HostCapacity, requested installationResources, provided map[string]bool) (*installationResources, error) {
	usable := host.Usable()
	fmt.Fprintf(output, "Detected container-host capacity: %dm CPU / %d MiB RAM.\nRequired host headroom: %dm CPU / %d MiB RAM.\n",
		host.Capacity.CPUMillis, host.Capacity.MemoryMB, host.Overhead.CPUMillis, host.Overhead.MemoryMB)
	fmt.Fprintln(output, "The site budget is shared by all sites and their development, staging and production environments.")
	fmt.Fprintln(output, "Detected capacity is not dedicated to this worker. On Docker Desktop or a shared host, other workers and services compete for it; choose a lower budget to leave them enough capacity.")
	if !provided["cpu-millis"] {
		fallback := usable.CPUMillis
		if requested.CPUMillis > 0 {
			fallback = requested.CPUMillis
		}
		recommended, err := installationResourceDefault("AERIS_HOST_CPU_MILLIS", fallback)
		if err != nil {
			return nil, err
		}
		requested.CPUMillis, err = promptResourceNumber(input, output, "Usable site CPU budget (millicores)", recommended)
		if err != nil {
			return nil, err
		}
	}
	if !provided["memory-mb"] {
		fallback := usable.MemoryMB
		if requested.MemoryMB > 0 {
			fallback = requested.MemoryMB
		}
		recommended, err := installationResourceDefault("AERIS_HOST_MEMORY_MB", fallback)
		if err != nil {
			return nil, err
		}
		requested.MemoryMB, err = promptResourceNumber(input, output, "Usable site RAM budget (MiB)", recommended)
		if err != nil {
			return nil, err
		}
	}
	if err := host.ValidateBudget(requested.ServiceLimit); err != nil {
		return nil, err
	}
	if err := requested.validate(); err != nil {
		return nil, err
	}
	fmt.Fprintf(output, "Selected site budget: %dm CPU / %d MiB RAM.\n", requested.CPUMillis, requested.MemoryMB)
	if requested.MaxEnvironments > 0 {
		fmt.Fprintf(output, "Maximum installed or reserved environments: %d.\n", requested.MaxEnvironments)
	}
	for _, name := range []string{"development", "staging", "production"} {
		if limit := requested.EnvironmentTypeLimits[name]; limit > 0 {
			fmt.Fprintf(output, "Maximum installed or reserved %s environments: %d.\n", name, limit)
		}
	}
	fmt.Fprintln(output, "Each environment must fit the remaining CPU, RAM and disk capacity. These settings will be saved in the installation config.")
	return &requested, nil
}

func installationResourceDefault(name string, fallback int64) (int64, error) {
	value := os.Getenv(name)
	if value == "" {
		return fallback, nil
	}
	number, err := strconv.ParseInt(value, 10, 64)
	if err != nil || number <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return number, nil
}

func promptResourceNumber(input io.Reader, output io.Writer, label string, recommended int64) (int64, error) {
	fmt.Fprintf(output, "%s [%d] (Enter to accept): ", label, recommended)
	line, err := readInputLine(input)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", label, err)
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return recommended, nil
	}
	value, err := strconv.ParseInt(line, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer", label)
	}
	return value, nil
}
