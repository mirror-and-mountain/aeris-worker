package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

func runConfigure(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("configure", flag.ContinueOnError)
	flags.SetOutput(stderr)
	cpu := flags.Int64("cpu-millis", 0, "total site CPU budget in millicores")
	memory := flags.Int64("memory-mb", 0, "total site RAM budget in MiB")
	maxEnvironments := flags.Int64("max-environments", 0, "maximum installed and reserved environments; 0 means no count limit")
	maxDevelopment := flags.Int64("max-development-environments", 0, "maximum development environments; 0 means no type limit")
	maxStaging := flags.Int64("max-staging-environments", 0, "maximum staging environments; 0 means no type limit")
	maxProduction := flags.Int64("max-production-environments", 0, "maximum production environments; 0 means no type limit")
	sizePolicy := flags.String("hosting-size-policy", "", "complete hosting size policy as JSON; {} disables")
	sshBind := flags.String("ssh-bind-address", "", "SSH listener bind IP (empty restores loopback)")
	sshHost := flags.String("ssh-public-host", "", "public SSH hostname or IP (empty restores localhost)")
	sshMode := flags.String("ssh-firewall-mode", "", "SSH firewall ownership: manual or managed (Linux Docker/nftables)")
	sshStart := flags.Int("ssh-port-start", 0, "first exclusively reserved native SSH TCP port (default 49152)")
	sshEnd := flags.Int("ssh-port-end", 0, "last exclusively reserved native SSH TCP port (default 65535)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintf(stderr, "Error: unexpected configure argument %q\n", flags.Arg(0))
		return 2
	}
	provided := make(map[string]bool)
	flags.Visit(func(f *flag.Flag) { provided[f.Name] = true })
	if len(provided) == 0 {
		fmt.Fprintln(stderr, "Error: specify at least one setting; see aeris configure --help.")
		return 2
	}
	if err := requireRoot("configure"); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	paths, err := currentInstallPaths()
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	updateLock, err := reserveNoActiveUpdate(paths.root)
	if err != nil {
		fmt.Fprintf(stderr, "Error reserving installation: %v\n", err)
		return 1
	}
	defer updateLock.Close()
	paths, config, err := loadInstallation()
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	if version != config.Version {
		fmt.Fprintln(stderr, "Error: use the installed worker's matching aeris executable to change its configuration.")
		return 1
	}
	lock, err := sites.AcquireWorkerDataLock(config.DataDir)
	if err != nil {
		fmt.Fprintf(stderr, "Error: stop the worker with 'aeris stop' before configuring it: %v\n", err)
		return 1
	}
	defer lock.Close()
	data, err := os.ReadFile(filepath.Join(paths.root, "config.json"))
	if err != nil {
		fmt.Fprintf(stderr, "Error reading worker configuration: %v\n", err)
		return 1
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var existing installationConfig
	if err := decoder.Decode(&existing); err != nil {
		fmt.Fprintf(stderr, "Error: worker configuration contains unsupported fields or values: %v\n", err)
		return 1
	}
	if provided["cpu-millis"] || provided["memory-mb"] || provided["max-environments"] ||
		provided["max-development-environments"] || provided["max-staging-environments"] || provided["max-production-environments"] || provided["hosting-size-policy"] {
		resources := installationResources{}
		if config.Resources != nil {
			resources = *config.Resources
		}
		if provided["cpu-millis"] {
			resources.CPUMillis = *cpu
		}
		if provided["memory-mb"] {
			resources.MemoryMB = *memory
		}
		if provided["max-environments"] {
			resources.MaxEnvironments = *maxEnvironments
		}
		if provided["hosting-size-policy"] {
			resources.HostingSizePolicy, err = sites.ParseHostingSizePolicy(*sizePolicy)
			if err != nil {
				fmt.Fprintf(stderr, "Error configuring hosting size policy: %v\n", err)
				return 1
			}
		}
		for name, setting := range map[string]struct {
			value *int64
			flag  string
		}{
			"development": {maxDevelopment, "max-development-environments"},
			"staging":     {maxStaging, "max-staging-environments"},
			"production":  {maxProduction, "max-production-environments"},
		} {
			if provided[setting.flag] {
				if resources.EnvironmentTypeLimits == nil {
					resources.EnvironmentTypeLimits = sites.EnvironmentTypeLimits{}
				}
				resources.EnvironmentTypeLimits[name] = *setting.value
			}
		}
		if err := resources.validate(); err != nil {
			fmt.Fprintf(stderr, "Error configuring site resources: %v\n", err)
			return 1
		}
		if config.Home == "" {
			config.Home, err = serviceHome()
			if err != nil {
				fmt.Fprintf(stderr, "Error configuring service home: %v\n", err)
				return 1
			}
		}
		host, err := inspectInstallationCapacity(ctx, config)
		if err != nil {
			fmt.Fprintf(stderr, "Error checking installation capacity: %v\n", err)
			return 1
		}
		if err := host.ValidateBudget(resources.ServiceLimit); err != nil {
			fmt.Fprintf(stderr, "Error configuring site resources: %v\n", err)
			return 1
		}
		if err := sites.ValidateConfiguredBudgetLocked(lock, resources.ServiceLimit, resources.MaxEnvironments, resources.EnvironmentTypeLimits, config.SiteIDStart, config.SiteIDEnd, resources.HostingSizePolicy); err != nil {
			fmt.Fprintf(stderr, "Error checking existing reservations: %v\n", err)
			return 1
		}
		config.Resources = &resources
	}
	if provided["ssh-bind-address"] {
		config.SSHBindAddress = *sshBind
	}
	if provided["ssh-public-host"] {
		config.SSHPublicHost = *sshHost
	}
	if provided["ssh-firewall-mode"] {
		config.SSHFirewallMode = *sshMode
	}
	if provided["ssh-port-start"] {
		config.SSHPortStart = *sshStart
	}
	if provided["ssh-port-end"] {
		config.SSHPortEnd = *sshEnd
	}
	if err := sites.ValidSSHConfiguration(config.SSHBindAddress, config.SSHPublicHost); err != nil {
		fmt.Fprintf(stderr, "Error configuring SSH: %v\n", err)
		return 1
	}
	if err := sites.ValidSSHPolicy(config.SSHFirewallMode, config.SSHPortStart, config.SSHPortEnd); err != nil {
		fmt.Fprintf(stderr, "Error configuring SSH: %v\n", err)
		return 1
	}
	if config.SSHFirewallMode == "managed" && (runtime.GOOS != "linux" || config.Engine != "docker") {
		fmt.Fprintln(stderr, "Error configuring SSH: managed firewall requires a Linux Docker worker.")
		return 1
	}
	if err := replaceInstallationConfig(paths.root, config); err != nil {
		fmt.Fprintf(stderr, "Error saving worker configuration: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "Worker configuration saved. Run 'aeris run' to start the worker with the new settings.")
	return 0
}
