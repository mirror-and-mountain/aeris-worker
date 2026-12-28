package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/api"
	"github.com/mirror-and-mountain/aeris-worker/internal/connectors"
	"github.com/mirror-and-mountain/aeris-worker/internal/dnsproxy"
	"github.com/mirror-and-mountain/aeris-worker/internal/runtimerelease"
	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

var version = "dev"

type runtimeDefaultConfigurer interface {
	DefaultRuntimeRelease() (*runtimerelease.Snapshot, error)
	SetDefaultRuntimeRelease(context.Context, string, string) (*runtimerelease.Snapshot, error)
}

func initialWorkerReadinessTimeout(config installationConfig) time.Duration {
	if config.RuntimeReference != "" {
		return 11 * time.Minute
	}
	return 20 * time.Second
}

func configureBundledRuntime(ctx context.Context, manager runtimeDefaultConfigurer, reference, releaseVersion string) error {
	if reference == "" && releaseVersion == "" {
		return nil
	}
	if reference == "" || releaseVersion == "" || !releaseTagPattern.MatchString(releaseVersion) ||
		!runtimeReferencePattern.MatchString(reference) {
		return fmt.Errorf("incomplete or invalid bundled runtime release selection")
	}
	current, err := manager.DefaultRuntimeRelease()
	if err != nil {
		return fmt.Errorf("read installed runtime default: %w", err)
	}
	if current != nil {
		if current.Reference != reference || current.Manifest.Version != releaseVersion {
			return fmt.Errorf("installed runtime default does not match the provisioning profile")
		}
		return nil
	}
	selected, err := manager.SetDefaultRuntimeRelease(ctx, reference, releaseVersion)
	if err != nil {
		return fmt.Errorf("apply provisioning runtime release: %w", err)
	}
	if selected == nil || selected.Reference != reference || selected.Manifest.Version != releaseVersion {
		return fmt.Errorf("worker selected a different runtime release than the provisioning profile")
	}
	return nil
}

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
	case "install":
		return runInstall(ctx, args[1:], os.Stdin, stdout, stderr)
	case "configure":
		return runConfigure(ctx, args[1:], stdout, stderr)
	case "run":
		return runInstalledService(args[1:], stdout, stderr)
	case "status":
		return runStatus(ctx, args[1:], stdout, stderr)
	case "inspect":
		return runInspect(ctx, args[1:], stdout, stderr)
	case "serve-installed":
		return serveInstalled(ctx, args[1:], stdout, stderr)
	case "update-executor":
		return runUpdateExecutor(ctx, args[1:], stdout, stderr)
	case "dns-proxy":
		if len(args) != 1 {
			fmt.Fprintln(stderr, "Error: dns-proxy takes no arguments")
			return 2
		}
		if err := dnsproxy.Run(ctx); err != nil {
			fmt.Fprintf(stderr, "Error running DNS proxy: %v\n", err)
			return 1
		}
		return 0
	case "network-guard":
		return runNetworkGuard(args[1:], stderr)
	case "stop":
		return stopInstalledService(args[1:], stdout, stderr)
	case "update":
		return runUpdate(ctx, args[1:], os.Stdin, stdout, stderr)
	case "renew-identity":
		return runRenewIdentity(ctx, args[1:], os.Stdin, stdout, stderr)
	case "decommission":
		return runDecommission(ctx, args[1:], os.Stdin, stdout, stderr)
	case "uninstall":
		return runUninstall(ctx, args[1:], os.Stdin, stdout, stderr)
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
  install   Install this bundle as a managed worker service
  configure Change installed worker budgets while stopped
  run       Start the installed worker service in the background
  status    Check whether the installed worker service is running
  inspect   Show observed resources for this worker's running environments
  stop      Stop the installed worker service
  update    Update the installed worker to a tagged release
  renew-identity  Replace stopped worker credentials using a portal renewal bundle
  decommission  Stop only managed site containers; keep site data
  uninstall Remove the worker installation; keep site data
  serve     Run the API in the foreground using environment configuration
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
	manager, err := sites.NewManager(workerCtx, os.Getenv("AERIS_DATA_DIR"), os.Getenv("AERIS_TEMPLATES_DIR"), engine)
	if err != nil {
		cancel()
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	runtimeCtx, runtimeCancel := context.WithTimeout(workerCtx, 10*time.Minute)
	err = configureBundledRuntime(runtimeCtx, manager, os.Getenv("AERIS_DEFAULT_RUNTIME_REFERENCE"),
		os.Getenv("AERIS_DEFAULT_RUNTIME_VERSION"))
	runtimeCancel()
	if err != nil {
		cancel()
		manager.Close()
		fmt.Fprintf(stderr, "Error configuring the selected runtime release: %v\n", err)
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
	var updater api.WorkerUpdateService = unavailableUpdater{}
	if os.Getenv("AERIS_INSTALL_DIR") != "" {
		paths, config, loadErr := loadInstallation()
		if loadErr != nil {
			cancel()
			_ = connector.Close()
			_ = manager.Close()
			fmt.Fprintf(stderr, "Error configuring remote updates: %v\n", loadErr)
			return 1
		}
		updater = &installedUpdater{paths: paths, config: config}
	}
	mutationGate := api.NewMutationGate(updater)
	handler := api.NewHandlerWithGate(token, manager, updater, mutationGate)
	if bound, gatewayErr := manager.StartEditorGateway(); gatewayErr != nil {
		cancel()
		_ = connector.Close()
		_ = manager.Close()
		fmt.Fprintf(stderr, "Error configuring browser editor gateway: %v\n", gatewayErr)
		return 1
	} else if bound != nil {
		fmt.Fprintf(stdout, "Aeris browser editor gateway listening on %s (public origin %s)\n", bound, manager.EditorGatewayURL())
	}
	err = api.Serve(workerCtx, *address, api.WithConnector(token, connector, handler, mutationGate), tlsConfig, func(bound net.Addr) {
		fmt.Fprintf(stdout, "Aeris API listening on %s\n", bound)
	})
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
