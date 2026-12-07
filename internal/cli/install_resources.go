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
	MaxSites int64 `json:"max_sites,omitempty"`
}

func (r installationResources) validate() error {
	if r.CPUMillis <= 0 || r.MemoryMB <= 0 {
		return errors.New("CPU and memory budgets must be positive integers")
	}
	if r.MaxSites < 0 || r.MaxSites > 100000 {
		return errors.New("site ceiling must be between 1 and 100000, or 0 to derive it from the budget")
	}
	return nil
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
	fmt.Fprintln(output, "The site budget is shared by all sites and their development, staging and production environments. On a shared host, leave additional capacity for other workers and services.")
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
	if !provided["max-sites"] {
		recommended, err := installationResourceDefault("AERIS_HOST_MAX_SITES", requested.MaxSites)
		if err != nil {
			return nil, err
		}
		requested.MaxSites, err = promptResourceNumber(input, output, "Maximum logical sites (0 = derive from budget; each site can have three environments)", recommended)
		if err != nil {
			return nil, err
		}
	}
	if err := requested.validate(); err != nil {
		return nil, err
	}
	fmt.Fprintf(output, "Selected site budget: %dm CPU / %d MiB RAM.\n", requested.CPUMillis, requested.MemoryMB)
	if requested.MaxSites == 0 {
		fmt.Fprintln(output, "Site ceiling: automatically derived from the standard complete-site cost.")
	} else {
		fmt.Fprintf(output, "Site ceiling: %d logical sites.\n", requested.MaxSites)
	}
	fmt.Fprintln(output, "A site ceiling is not a capacity guarantee. Every complete site plan must still fit CPU, RAM and disk limits. These settings will be saved in the installation config.")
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
