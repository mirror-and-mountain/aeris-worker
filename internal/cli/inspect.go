package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"text/tabwriter"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

func runInspect(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
			fmt.Fprintln(stdout, "Usage: aeris inspect")
			return 0
		}
		fmt.Fprintf(stderr, "Error: unexpected inspect argument %q\n", args[0])
		return 2
	}
	root, engine := os.Getenv("AERIS_DATA_DIR"), os.Getenv("AERIS_CONTAINER_ENGINE")
	var executable string
	var env []string
	var err error
	if root != "" {
		if engine == "" {
			engine = "podman" // matches foreground serve
		}
		if engine == "docker" {
			executable, err = exec.LookPath(engine)
			env = os.Environ()
		}
	} else {
		_, config, loadErr := loadInstallation()
		if loadErr != nil {
			fmt.Fprintf(stderr, "Error: %v\n", loadErr)
			return 1
		}
		root, engine = config.DataDir, config.Engine
		if engine == "docker" {
			if config.Home == "" {
				config.Home, err = serviceHome()
			}
			if err == nil {
				executable, err = findServiceExecutable(engine, config.Path)
			}
			env = serviceEnvironment(config)
		}
	}
	if engine != "docker" {
		fmt.Fprintln(stderr, "Error: inspect requires a Docker-configured worker; Podman metrics are not supported.")
		return 1
	}
	if err != nil {
		fmt.Fprintf(stderr, "Error locating Docker for the worker: %v\n", err)
		return 1
	}
	usage, err := sites.InspectUsage(ctx, root, executable, env)
	if err != nil {
		fmt.Fprintf(stderr, "Error inspecting worker: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Running site environments: %d\n", len(usage))
	if len(usage) == 0 {
		fmt.Fprintln(stdout, "No running site environments found.")
		return 0
	}
	fmt.Fprintln(stdout, "Observed Docker usage (snapshot; CPU may exceed 100%):")
	table := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "SITE\tENVIRONMENT\tCONTAINERS\tCPU\tMEMORY USED\tMEMORY LIMIT")
	var total sites.EnvironmentUsage
	for _, row := range usage {
		fmt.Fprintf(table, "%s\t%s\t%d\t%.2f%%\t%.2f MiB\t%.2f MiB\n",
			row.Slug, row.Environment, row.Containers, row.CPUPercent, row.MemoryBytes/(1<<20), row.MemoryLimitBytes/(1<<20))
		total.Containers += row.Containers
		total.CPUPercent += row.CPUPercent
		total.MemoryBytes += row.MemoryBytes
		total.MemoryLimitBytes += row.MemoryLimitBytes
	}
	fmt.Fprintf(table, "TOTAL\t-\t%d\t%.2f%%\t%.2f MiB\t%.2f MiB\n",
		total.Containers, total.CPUPercent, total.MemoryBytes/(1<<20), total.MemoryLimitBytes/(1<<20))
	if err := table.Flush(); err != nil {
		fmt.Fprintf(stderr, "Error writing inspection: %v\n", err)
		return 1
	}
	return 0
}
