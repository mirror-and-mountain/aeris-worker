package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/mirror-and-mountain/aeris-worker/internal/api"
	"github.com/mirror-and-mountain/aeris-worker/internal/connectors"
	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

const version = "dev"

func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stdout)
		return 0
	}

	switch args[0] {
	case "help", "-h", "--help":
		printUsage(stdout)
		return 0
	case "version", "-v", "--version":
		fmt.Fprintf(stdout, "aeris %s\n", version)
		return 0
	case "serve":
		return runServer(ctx, args[1:], stdout, stderr)
	case "site":
		return runSite(ctx, args[1:], os.Stdin, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "Error: unknown command %q\n", args[0])
		fmt.Fprintln(stderr, "Run 'aeris help' to see available commands.")
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage: aeris <command>

Commands:
  serve     Start the private manager API
  site      Create and manage development sites
  help      Show this help
  version   Show version information`)
}

func runServer(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.SetOutput(stderr)
	address := flags.String("listen", "127.0.0.1:8081", "address for the manager API")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintf(stderr, "Error: unexpected serve argument %q\n", flags.Arg(0))
		return 2
	}

	token, err := apiToken()
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 2
	}
	tlsConfig, err := api.ServerTLS(*address, os.Getenv("AERIS_TLS_CERT"), os.Getenv("AERIS_TLS_KEY"), os.Getenv("AERIS_TLS_CLIENT_CA"))
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 2
	}

	engine := os.Getenv("AERIS_CONTAINER_ENGINE")
	if engine == "" {
		engine = "podman"
	}
	workerCtx, cancel := context.WithCancel(ctx)
	manager, err := sites.NewManager(workerCtx, os.Getenv("AERIS_DATA_DIR"), os.Getenv("AERIS_COMPOSE_DIR"), engine)
	if err != nil {
		cancel()
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Starting Aeris API on %s\n", *address)
	connector, err := connectors.New(workerCtx, os.Getenv("AERIS_DATA_DIR"))
	if err != nil {
		cancel()
		manager.Close()
		fmt.Fprintf(stderr, "Error initializing managed connector: %v\n", err)
		return 1
	}
	err = api.Serve(workerCtx, *address, api.WithConnector(token, connector, api.NewHandler(token, manager)), tlsConfig)
	cancel()
	connectorErr := connector.Close()
	closeErr := manager.Close()
	if err != nil || closeErr != nil || connectorErr != nil {
		if err != nil {
			fmt.Fprintf(stderr, "Error: %v\n", err)
		}
		if closeErr != nil {
			fmt.Fprintf(stderr, "Error closing site manager: %v\n", closeErr)
		}
		if connectorErr != nil {
			fmt.Fprintf(stderr, "Error closing managed connector: %v\n", connectorErr)
		}
		return 1
	}
	return 0
}
