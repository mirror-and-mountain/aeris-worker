package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"debug/buildinfo"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/api"
	"github.com/mirror-and-mountain/aeris-worker/internal/apps"
	"github.com/mirror-and-mountain/aeris-worker/internal/connectors"
	"github.com/mirror-and-mountain/aeris-worker/internal/networkguard"
	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
	"github.com/mirror-and-mountain/aeris-worker/internal/stack"
)

const (
	workerServiceName       = "aeris-worker"
	workerUpdateServiceName = "aeris-worker-update"
	workerLaunchLabel       = "com.mirrorandmountain.aeris-worker"
	workerUpdateLaunchLabel = "com.mirrorandmountain.aeris-worker-update"
	sourceRepository        = "https://github.com/mirror-and-mountain/aeris-worker.git"
)

const bundleResourceSizingVersion = 1
const bundleCapacityPolicyVersion = 1
const bundleUnattendedInstallVersion = 1
const bundleRuntimeDefaultVersion = 1

var releaseTagPattern = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-((?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
var runtimeReferencePattern = regexp.MustCompile(`^ghcr\.io/mirror-and-mountain/aeris-worker-release@sha256:[a-f0-9]{64}$`)
var errWorkerTLSIdentityMismatch = errors.New("listener does not present the installed worker TLS identity")

type bundleConfig struct {
	Listen              string                 `json:"listen"`
	Version             string                 `json:"version"`
	CloudflaredRequired bool                   `json:"cloudflared_required,omitempty"`
	Resources           *installationResources `json:"resources,omitempty"`
	RuntimeVersion      string                 `json:"runtime_version,omitempty"`
	RuntimeReference    string                 `json:"runtime_reference,omitempty"`
}

func applicationDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect installation directory %s: %w", path, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0022 != 0 {
		return fmt.Errorf("installation directory %s must be a real directory not writable by group or others", path)
	}
	return nil
}

func validateBundleCertificates(certPath, caPath string) error {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return fmt.Errorf("read worker certificate: %w", err)
	}
	workerCerts, err := parseCertificatePEM(certPEM, "credentials/worker.crt")
	if err != nil {
		return err
	}
	if len(workerCerts) == 0 {
		return errors.New("credentials/worker.crt must begin with a PEM certificate")
	}
	cert := workerCerts[0]
	hasServerAuth := false
	for _, usage := range cert.ExtKeyUsage {
		if usage == x509.ExtKeyUsageServerAuth {
			hasServerAuth = true
		}
	}
	if !hasServerAuth || (len(cert.DNSNames) == 0 && len(cert.IPAddresses) == 0) {
		return errors.New("worker.crt must include serverAuth usage and at least one DNS or IP SAN")
	}
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		return fmt.Errorf("read client CA: %w", err)
	}
	caCerts, err := parseCertificatePEM(caPEM, "credentials/ca.crt")
	if err != nil {
		return err
	}
	if len(caCerts) == 0 {
		return errors.New("credentials/ca.crt must begin with a PEM CA certificate")
	}
	roots := x509.NewCertPool()
	for _, ca := range caCerts {
		if !ca.IsCA {
			return errors.New("credentials/ca.crt must contain only CA certificates")
		}
		roots.AddCert(ca)
	}
	intermediates := x509.NewCertPool()
	for _, intermediate := range workerCerts[1:] {
		intermediates.AddCert(intermediate)
	}
	if _, err := cert.Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: intermediates,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		return fmt.Errorf("worker certificate is not trusted by credentials/ca.crt: %w", err)
	}
	return nil
}

func parseCertificatePEM(data []byte, name string) ([]*x509.Certificate, error) {
	var certificates []*x509.Certificate
	for len(bytes.TrimSpace(data)) > 0 {
		block, rest := pem.Decode(data)
		if block == nil || block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("%s must contain only PEM certificates", name)
		}
		certificate, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse certificate in %s: %w", name, err)
		}
		certificates = append(certificates, certificate)
		data = rest
	}
	return certificates, nil
}

type installationConfig struct {
	Listen           string                 `json:"listen"`
	Version          string                 `json:"version"`
	InstallDir       string                 `json:"install_dir"`
	DataDir          string                 `json:"data_dir"`
	CredentialsDir   string                 `json:"credentials_dir"`
	Engine           string                 `json:"engine"`
	Path             string                 `json:"path,omitempty"`
	Home             string                 `json:"home,omitempty"`
	Resources        *installationResources `json:"resources,omitempty"`
	RuntimeVersion   string                 `json:"runtime_version,omitempty"`
	RuntimeReference string                 `json:"runtime_reference,omitempty"`
	NetworkGuard     *networkguard.Config   `json:"network_guard,omitempty"`
	SiteIDStart      uint32                 `json:"site_id_start,omitempty"`
	SiteIDEnd        uint32                 `json:"site_id_end,omitempty"`
	SSHBindAddress   string                 `json:"ssh_bind_address,omitempty"`
	SSHPublicHost    string                 `json:"ssh_public_host,omitempty"`
	SSHFirewallMode  string                 `json:"ssh_firewall_mode,omitempty"`
	SSHPortStart     int                    `json:"ssh_port_start,omitempty"`
	SSHPortEnd       int                    `json:"ssh_port_end,omitempty"`
	ReuseData        bool                   `json:"-"`
}

type installPaths struct {
	root           string
	data           string
	credentials    string
	service        string
	updateService  string
	networkService string
	networkTimer   string
	dockerDropIn   string
	binLink        string
	serviceOS      string
	sudo           bool
}

type serviceExecutor func(context.Context, string, ...string) error

func rootOwnedPath(path string) bool {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	for current := resolved; ; current = filepath.Dir(current) {
		info, err := os.Stat(current)
		if err != nil || info.Mode().Perm()&0022 != 0 {
			return false
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 {
			return false
		}
		parent := filepath.Dir(current)
		if parent == current {
			return true
		}
	}
}

func serviceSearchPath(extra string) string {
	return serviceSearchPathForOS(extra, runtime.GOOS)
}

func serviceSearchPathForOS(extra, serviceOS string) string {
	candidates := append([]string(nil), filepath.SplitList(extra)...)
	if serviceOS == "darwin" {
		candidates = append(candidates, "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin")
	} else {
		candidates = append(candidates, "/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin")
	}
	var safe []string
	seen := make(map[string]bool)
	for _, candidate := range candidates {
		if !filepath.IsAbs(candidate) {
			continue
		}
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil || (serviceOS != "darwin" && !rootOwnedPath(resolved)) {
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.IsDir() || seen[resolved] {
			continue
		}
		seen[resolved] = true
		safe = append(safe, resolved)
	}
	return strings.Join(safe, string(os.PathListSeparator))
}

func serviceHome() (string, error) {
	if runtime.GOOS == "darwin" {
		home, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			return "", errors.New("cannot determine the macOS user's home directory")
		}
		return filepath.EvalSymlinks(home)
	}
	account, err := user.Current()
	if err != nil {
		return "", fmt.Errorf("determine root service home directory: %w", err)
	}
	home, err := filepath.Abs(account.HomeDir)
	if err != nil {
		return "", fmt.Errorf("resolve root service home directory: %w", err)
	}
	if !rootOwnedPath(home) {
		return "", fmt.Errorf("root service home %s is not root-owned and private; repair the root account home before installing", home)
	}
	resolved, err := filepath.EvalSymlinks(home)
	if err != nil {
		return "", err
	}
	return resolved, nil
}

func findServiceExecutable(name, pathValue string) (string, error) {
	var unsafe []string
	for _, directory := range filepath.SplitList(pathValue) {
		candidate := filepath.Join(directory, name)
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 || (runtime.GOOS != "darwin" && !rootOwnedPath(resolved)) {
			unsafe = append(unsafe, resolved)
			continue
		}
		return resolved, nil
	}
	return "", fmt.Errorf("%s was not found on the service PATH%s", name, func() string {
		if len(unsafe) == 0 {
			return ""
		}
		return "; rejected non-root-owned or writable candidates: " + strings.Join(unsafe, ", ")
	}())
}

func serviceEnvironment(config installationConfig) []string {
	return []string{"PATH=" + config.Path, "HOME=" + config.Home}
}

func configureServiceEnvironment(config installationConfig) error {
	if err := sites.ValidSSHConfiguration(config.SSHBindAddress, config.SSHPublicHost); err != nil {
		return err
	}
	if err := sites.ValidSSHPolicy(config.SSHFirewallMode, config.SSHPortStart, config.SSHPortEnd); err != nil {
		return err
	}
	values := map[string]string{"AERIS_SSH_BIND_ADDRESS": config.SSHBindAddress, "AERIS_SSH_PUBLIC_HOST": config.SSHPublicHost,
		"AERIS_SSH_FIREWALL_MODE": config.SSHFirewallMode, "AERIS_SSH_PORT_START": "", "AERIS_SSH_PORT_END": "",
		"AERIS_DEFAULT_RUNTIME_VERSION": config.RuntimeVersion, "AERIS_DEFAULT_RUNTIME_REFERENCE": config.RuntimeReference}
	if (config.RuntimeVersion == "") != (config.RuntimeReference == "") ||
		(config.RuntimeVersion != "" && (!releaseTagPattern.MatchString(config.RuntimeVersion) ||
			!runtimeReferencePattern.MatchString(config.RuntimeReference))) {
		return errors.New("invalid installed runtime release selection")
	}
	if config.SSHPortStart != 0 {
		values["AERIS_SSH_PORT_START"] = strconv.Itoa(config.SSHPortStart)
	}
	if config.SSHPortEnd != 0 {
		values["AERIS_SSH_PORT_END"] = strconv.Itoa(config.SSHPortEnd)
	}
	for name, value := range values {
		if err := os.Setenv(name, value); err != nil {
			return fmt.Errorf("configure %s: %w", name, err)
		}
	}
	if config.Resources != nil {
		if err := config.Resources.validate(); err != nil {
			return fmt.Errorf("invalid installed resource configuration: %w", err)
		}
		for name, value := range map[string]int64{
			"AERIS_HOST_CPU_MILLIS":              config.Resources.CPUMillis,
			"AERIS_HOST_MEMORY_MB":               config.Resources.MemoryMB,
			"AERIS_MAX_ENVIRONMENTS":             config.Resources.MaxEnvironments,
			"AERIS_MAX_DEVELOPMENT_ENVIRONMENTS": config.Resources.EnvironmentTypeLimits["development"],
			"AERIS_MAX_STAGING_ENVIRONMENTS":     config.Resources.EnvironmentTypeLimits["staging"],
			"AERIS_MAX_PRODUCTION_ENVIRONMENTS":  config.Resources.EnvironmentTypeLimits["production"],
		} {
			if err := os.Setenv(name, strconv.FormatInt(value, 10)); err != nil {
				return fmt.Errorf("configure %s: %w", name, err)
			}
		}
		policy := config.Resources.HostingSizePolicy
		if policy == nil {
			policy = sites.HostingSizePolicy{}
		}
		encoded, err := json.Marshal(policy)
		if err != nil {
			return fmt.Errorf("encode hosting size policy: %w", err)
		}
		if err := os.Setenv("AERIS_HOSTING_SIZE_POLICY", string(encoded)); err != nil {
			return fmt.Errorf("configure hosting size policy: %w", err)
		}
	}
	if config.Home == "" {
		var err error
		config.Home, err = serviceHome()
		if err != nil {
			return err
		}
	}
	for _, name := range []string{
		"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "DOCKER_TLS_VERIFY",
		"DOCKER_CERT_PATH", "CONTAINER_HOST", "CONTAINER_CONNECTION",
	} {
		if err := os.Unsetenv(name); err != nil {
			return fmt.Errorf("clear %s: %w", name, err)
		}
	}
	for _, entry := range serviceEnvironment(config) {
		name, value, _ := strings.Cut(entry, "=")
		if err := os.Setenv(name, value); err != nil {
			return fmt.Errorf("configure %s: %w", name, err)
		}
	}
	return nil
}

type engineCommandRunner func(context.Context, string, []string, []string) ([]byte, error)

func checkContainerEngine(ctx context.Context, config installationConfig) error {
	executable, err := findServiceExecutable(config.Engine, config.Path)
	if err != nil {
		return fmt.Errorf("container engine %q is unavailable to the worker service: %w", config.Engine, err)
	}
	return checkContainerEngineWith(ctx, config, func(ctx context.Context, _ string, args, environment []string) ([]byte, error) {
		command := exec.CommandContext(ctx, executable, args...)
		command.Env = environment
		return command.CombinedOutput()
	})
}

func checkContainerEngineWith(ctx context.Context, config installationConfig, run engineCommandRunner) error {
	if config.Engine != "docker" && config.Engine != "podman" {
		return errors.New("container engine must be docker or podman")
	}
	for _, check := range []struct {
		args []string
		name string
	}{
		{args: []string{"info"}, name: "daemon/runtime"},
		{args: []string{"compose", "version"}, name: "Compose provider"},
	} {
		output, err := run(ctx, config.Engine, check.args, serviceEnvironment(config))
		if err != nil {
			detail := strings.TrimSpace(string(output))
			if len(detail) > 1024 {
				detail = detail[:1024]
			}
			return fmt.Errorf("%s is not usable by the worker service (HOME=%s, PATH=%s): %w%s. Make the daemon and Compose provider available to the service account, then rerun install; no containers are started or changed by this check",
				check.name, config.Home, config.Path, err, func() string {
					if detail == "" {
						return ""
					}
					return ": " + detail
				}())
		}
	}
	return nil
}

func currentInstallPaths() (installPaths, error) {
	paths := installPaths{
		root:        "/opt/aeris-worker",
		data:        "/var/lib/aeris-worker",
		credentials: "/etc/aeris-worker/credentials",
		binLink:     "/usr/local/bin/aeris",
		serviceOS:   runtime.GOOS,
		sudo:        os.Geteuid() != 0,
	}
	switch runtime.GOOS {
	case "linux":
		paths.service = filepath.Join("/etc/systemd/system", workerServiceName+".service")
		paths.updateService = filepath.Join("/etc/systemd/system", workerUpdateServiceName+".service")
		paths.networkService = filepath.Join("/etc/systemd/system", "aeris-networkguard.service")
		paths.networkTimer = filepath.Join("/etc/systemd/system", "aeris-networkguard.timer")
		paths.dockerDropIn = filepath.Join("/etc/systemd/system", "docker.service.d", "10-aeris-networkguard.conf")
	case "darwin":
		if os.Geteuid() == 0 {
			return installPaths{}, errors.New("macOS workers must run as the signed-in user, not root")
		}
		home, err := serviceHome()
		if err != nil {
			return installPaths{}, err
		}
		base := filepath.Join(home, ".aeris")
		paths.root = filepath.Join(base, "worker")
		paths.data = filepath.Join(base, "data")
		paths.credentials = filepath.Join(base, "credentials")
		paths.binLink = filepath.Join(base, "bin", "aeris")
		paths.service = filepath.Join(home, "Library", "LaunchAgents", workerLaunchLabel+".plist")
		paths.updateService = filepath.Join(home, "Library", "LaunchAgents", workerUpdateLaunchLabel+".plist")
		paths.sudo = false
	default:
		return installPaths{}, fmt.Errorf("installable bundles support Linux and macOS; %s is unsupported", runtime.GOOS)
	}
	return paths, nil
}

func requireRoot(action string) error {
	if runtime.GOOS == "darwin" {
		if os.Geteuid() == 0 {
			return fmt.Errorf("%s must run as the signed-in macOS user, without sudo", action)
		}
		return nil
	}
	if os.Geteuid() != 0 {
		return fmt.Errorf("%s requires a host-wide root installation; run it with sudo", action)
	}
	return nil
}

func validateServiceListenAddress(serviceOS, address string) error {
	if serviceOS != "darwin" {
		return nil
	}
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	number, err := strconv.Atoi(port)
	if err != nil {
		return err
	}
	if number < 1024 {
		return errors.New("macOS user services require a worker API port of 1024 or higher; build a new bundle with an unprivileged port")
	}
	return nil
}

func parseNetworkGuardConfig(uplinksValue, protectedValue string) (*networkguard.Config, error) {
	config := &networkguard.Config{Uplinks: splitCommaValues(uplinksValue)}
	for _, value := range splitCommaValues(protectedValue) {
		prefix, err := netip.ParsePrefix(value)
		if err != nil || prefix != prefix.Masked() {
			return nil, fmt.Errorf("protected subnet %q must be a canonical IPv4 or IPv6 prefix", value)
		}
		config.ProtectedSubnets = append(config.ProtectedSubnets, prefix)
	}
	if _, err := networkguard.Transaction(*config); err != nil {
		return nil, err
	}
	return config, nil
}

func splitCommaValues(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	values := strings.Split(value, ",")
	for i := range values {
		values[i] = strings.TrimSpace(values[i])
	}
	return values
}

func validateSiteIDRange(start, end uint32) error {
	if start < 100000 || end < start || uint64(end)-uint64(start) > 65535 {
		return errors.New("reserve an exclusive site UID/GID range of at most 65536 IDs starting at 100000 or higher")
	}
	return nil
}

func validateDockerRuntimeList(data []byte, required string) error {
	var runtimes map[string]json.RawMessage
	if err := json.Unmarshal(data, &runtimes); err != nil || runtimes == nil {
		return errors.New("Docker did not report a valid runtime list")
	}
	if _, ok := runtimes[required]; !ok {
		return fmt.Errorf("Docker runtime %q is unavailable; install and register gVisor before installing Aeris", required)
	}
	return nil
}

func checkDockerRuntime(ctx context.Context, config installationConfig, required string) error {
	executable, err := findServiceExecutable(config.Engine, config.Path)
	if err != nil {
		return err
	}
	command := exec.CommandContext(ctx, executable, "info", "--format", "{{json .Runtimes}}")
	command.Env = serviceEnvironment(config)
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("inspect Docker runtimes: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return validateDockerRuntimeList(output, required)
}

func applyInstalledNetworkGuard(ctx context.Context, config installationConfig) error {
	if config.NetworkGuard == nil {
		return errors.New("network isolation configuration is missing")
	}
	bridges, err := networkguard.ManagedBridges(config.DataDir)
	if err != nil {
		return fmt.Errorf("read environment network reservations: %w", err)
	}
	policy := *config.NetworkGuard
	policy.Bridges = bridges
	return networkguard.Apply(ctx, policy)
}

func runNetworkGuard(args []string, stderr io.Writer) int {
	if len(args) != 1 || args[0] != "apply" {
		fmt.Fprintln(stderr, "Error: network-guard requires the apply action")
		return 2
	}
	_, config, err := loadInstallation()
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		err = applyInstalledNetworkGuard(ctx, config)
	}
	if err != nil {
		fmt.Fprintf(stderr, "Error applying network isolation policy: %v\n", err)
		return 1
	}
	return 0
}

func runInstall(ctx context.Context, args []string, input io.Reader, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("install", flag.ContinueOnError)
	flags.SetOutput(stderr)
	bundleDir := flags.String("bundle", ".", "path to the installable bundle root")
	engine := flags.String("engine", "", "container engine: docker or podman (default: detected engine)")
	reuseData := flags.Bool("reuse-data", false, "reattach the existing private Aeris data directory")
	cpu := flags.Int64("cpu-millis", 0, "usable site CPU budget; omitted: prompt with detected recommendation")
	memory := flags.Int64("memory-mb", 0, "usable site memory budget in MiB; omitted: prompt with detected recommendation")
	maxEnvironments := flags.Int64("max-environments", 0, "maximum installed and reserved environments; 0 means no count limit")
	maxDevelopment := flags.Int64("max-development-environments", 0, "maximum development environments; 0 means no type limit")
	maxStaging := flags.Int64("max-staging-environments", 0, "maximum staging environments; 0 means no type limit")
	maxProduction := flags.Int64("max-production-environments", 0, "maximum production environments; 0 means no type limit")
	sizePolicy := flags.String("hosting-size-policy", "", "complete hosting size policy as JSON; {} disables")
	unattended := flags.Bool("unattended", false, "install without interactive prompts; requires complete bundle defaults")
	uplinks := flags.String("network-uplinks", "", "comma-separated Docker host uplink interfaces (required on Linux)")
	protectedSubnets := flags.String("network-protected-subnets", "", "comma-separated non-public routed subnets that environments must not reach")
	siteIDStart := flags.Uint64("site-id-start", 0, "first host-reserved UID/GID for environment ownership (required on Linux)")
	siteIDEnd := flags.Uint64("site-id-end", 0, "last host-reserved UID/GID for environment ownership (required on Linux)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintf(stderr, "Error: unexpected install argument %q\n", flags.Arg(0))
		return 2
	}
	if err := requireRoot("install"); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	paths, err := currentInstallPaths()
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	config, err := validateBundle(*bundleDir)
	if err != nil {
		fmt.Fprintf(stderr, "Error: invalid bundle: %v\n", err)
		return 1
	}
	if err := validateServiceListenAddress(paths.serviceOS, config.Listen); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	if *engine != "" && *engine != "docker" && *engine != "podman" {
		fmt.Fprintln(stderr, "Error: --engine must be docker or podman")
		return 2
	}
	config.Path = serviceSearchPath(os.Getenv("AERIS_INSTALL_PATH"))
	config.Home, err = serviceHome()
	if err != nil {
		fmt.Fprintf(stderr, "Error configuring service environment: %v\n", err)
		return 1
	}
	if *engine == "" {
		if _, err := findServiceExecutable("docker", config.Path); err == nil {
			*engine = "docker"
		} else if _, err := findServiceExecutable("podman", config.Path); err == nil {
			*engine = "podman"
		} else {
			*engine = "docker"
		}
	}
	config.Engine, config.ReuseData = *engine, *reuseData
	if paths.serviceOS == "linux" {
		if config.Engine != "docker" {
			fmt.Fprintln(stderr, "Error: Linux isolation requires the local rootful Docker engine.")
			return 1
		}
		config.NetworkGuard, err = parseNetworkGuardConfig(*uplinks, *protectedSubnets)
		if err != nil {
			fmt.Fprintf(stderr, "Error configuring network isolation: %v\n", err)
			return 1
		}
		if *siteIDStart > 1<<31-1 || *siteIDEnd > 1<<31-1 {
			fmt.Fprintln(stderr, "Error: site ID range exceeds the supported value.")
			return 2
		}
		config.SiteIDStart, config.SiteIDEnd = uint32(*siteIDStart), uint32(*siteIDEnd)
		if err := validateSiteIDRange(config.SiteIDStart, config.SiteIDEnd); err != nil {
			fmt.Fprintf(stderr, "Error configuring environment ownership: %v\n", err)
			return 1
		}
	}
	if err := checkContainerEngine(ctx, config); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	if paths.serviceOS == "linux" {
		if err := checkDockerRuntime(ctx, config, "runsc"); err != nil {
			fmt.Fprintf(stderr, "Error configuring the gVisor runtime: %v\n", err)
			return 1
		}
	}
	if err := ensureNewInstallWithData(paths, config.ReuseData); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	if paths.serviceOS == "linux" && config.ReuseData {
		bridges, err := networkguard.ManagedBridges(paths.data)
		if err != nil {
			fmt.Fprintf(stderr, "Error: Linux isolation cannot reattach existing environment data: %v\n", err)
			return 1
		}
		if len(bridges) != 0 {
			fmt.Fprintln(stderr, "Error: Linux isolation requires an empty worker data directory; remove existing environments before installation.")
			return 1
		}
	}
	host, err := inspectInstallationCapacity(ctx, config)
	if err != nil {
		fmt.Fprintf(stderr, "Error checking installation capacity: %v\n", err)
		return 1
	}
	explicit := make(map[string]bool)
	provided := make(map[string]bool)
	flags.Visit(func(f *flag.Flag) {
		explicit[f.Name] = true
		provided[f.Name] = true
	})
	requested := installationResources{}
	if config.Resources != nil {
		requested = *config.Resources
	}
	if *unattended {
		if err := prepareUnattendedInstall(config, paths.serviceOS, provided, *uplinks, *protectedSubnets); err != nil {
			fmt.Fprintf(stderr, "Error: %v\n", err)
			return 1
		}
	}
	if explicit["cpu-millis"] {
		requested.CPUMillis = *cpu
	}
	if explicit["memory-mb"] {
		requested.MemoryMB = *memory
	}
	if explicit["max-environments"] {
		requested.MaxEnvironments = *maxEnvironments
	}
	if explicit["hosting-size-policy"] {
		requested.HostingSizePolicy, err = sites.ParseHostingSizePolicy(*sizePolicy)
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
		if explicit[setting.flag] {
			if requested.EnvironmentTypeLimits == nil {
				requested.EnvironmentTypeLimits = sites.EnvironmentTypeLimits{}
			}
			requested.EnvironmentTypeLimits[name] = *setting.value
		}
	}
	config.Resources, err = selectInstallationResources(input, stdout, host,
		requested, provided)
	if err != nil {
		fmt.Fprintf(stderr, "Error configuring site resources: %v\n", err)
		return 1
	}
	if paths.serviceOS == "darwin" {
		fmt.Fprintf(stdout, "This will install Aeris %s for this user at %s and start it when you sign in.\n", config.Version, paths.root)
	} else {
		fmt.Fprintf(stdout, "This will install Aeris %s host-wide at %s and register a boot-starting system service.\n", config.Version, paths.root)
	}
	if config.ReuseData {
		fmt.Fprintf(stdout, "The existing Aeris site data at %s will be reattached and preserved; it will not be overwritten.\n", paths.data)
	} else {
		fmt.Fprintf(stdout, "New site data will be stored at %s and preserved by uninstall.\n", paths.data)
	}
	confirmation := "install"
	if config.ReuseData {
		confirmation += " reuse " + paths.data
	}
	if !*unattended && !confirm(input, stdout, "Type '"+confirmation+"' to continue: ", confirmation) {
		fmt.Fprintln(stderr, "Installation cancelled.")
		return 1
	}
	config.InstallDir, config.DataDir, config.CredentialsDir = paths.root, paths.data, paths.credentials
	if err := installBundle(*bundleDir, paths, config); err != nil {
		fmt.Fprintf(stderr, "Error installing bundle: %v\n", err)
		return 1
	}
	if paths.serviceOS == "linux" {
		if err := applyInstalledNetworkGuard(ctx, config); err != nil {
			fmt.Fprintf(stderr, "Error applying the host network isolation policy: %v\n", err)
			return 1
		}
	}
	if err := serviceStart(ctx, paths, execService); err != nil {
		disableErr := serviceDisable(ctx, paths, execService)
		fmt.Fprintf(stderr, "Error starting installed worker service (installation remains at %s): %v\n", paths.root, errors.Join(err, disableErr))
		return 1
	}
	if err := waitForWorker(ctx, paths, config, initialWorkerReadinessTimeout(config)); err != nil {
		disableErr := serviceDisable(ctx, paths, execService)
		fmt.Fprintf(stderr, "Error confirming installed worker readiness: %v\n", errors.Join(err, disableErr))
		fmt.Fprintf(stderr, "Installation remains at %s for inspection or retry.\n", paths.root)
		return 1
	}
	fmt.Fprintf(stdout, "Installed Aeris %s and confirmed its API listener is active at %s.\n", config.Version, config.Listen)
	if paths.serviceOS == "darwin" {
		fmt.Fprintf(stdout, "Worker command: %s (add its directory to PATH for the short `aeris` command).\n", paths.binLink)
	}
	return 0
}

func prepareUnattendedInstall(config installationConfig, serviceOS string, provided map[string]bool, uplinks, protectedSubnets string) error {
	if config.Resources == nil {
		return errors.New("unattended installation requires complete resource defaults in bundle.json")
	}
	if serviceOS == "linux" && (!provided["network-uplinks"] || !provided["site-id-start"] || !provided["site-id-end"]) {
		return errors.New("unattended Linux installation requires --network-uplinks, --site-id-start and --site-id-end; no isolation settings were guessed")
	}
	if serviceOS == "linux" && (!provided["network-protected-subnets"] || strings.TrimSpace(protectedSubnets) == "") {
		return errors.New("unattended Linux installation requires --network-protected-subnets containing all non-public routed networks")
	}
	if serviceOS == "linux" && strings.TrimSpace(uplinks) == "" {
		return errors.New("unattended Linux installation requires at least one network uplink")
	}
	provided["cpu-millis"] = true
	provided["memory-mb"] = true
	return nil
}

func validateBundle(bundleDir string) (installationConfig, error) {
	root, err := filepath.Abs(bundleDir)
	if err != nil {
		return installationConfig{}, err
	}
	info, err := os.Lstat(root)
	if err != nil {
		return installationConfig{}, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return installationConfig{}, errors.New("bundle root must be a real directory")
	}
	for _, file := range []string{"aeris", "install.sh"} {
		if err := requireRegular(filepath.Join(root, file), true); err != nil {
			return installationConfig{}, err
		}
	}
	if err := validateBundleBinary(filepath.Join(root, "aeris")); err != nil {
		return installationConfig{}, err
	}
	if err := requireRegular(filepath.Join(root, "bundle.json"), false); err != nil {
		return installationConfig{}, err
	}
	data, err := os.ReadFile(filepath.Join(root, "bundle.json"))
	if err != nil {
		return installationConfig{}, fmt.Errorf("read bundle.json: %w", err)
	}
	var bundle bundleConfig
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&bundle); err != nil {
		return installationConfig{}, fmt.Errorf("decode bundle.json: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return installationConfig{}, errors.New("bundle.json must contain one JSON object")
	}
	if err := validateListenAddress(bundle.Listen); err != nil {
		return installationConfig{}, err
	}
	if err := validateListenPrivilege(bundle.Listen); err != nil {
		return installationConfig{}, err
	}
	if !releaseTagPattern.MatchString(bundle.Version) {
		return installationConfig{}, errors.New("bundle version must be an immutable-looking vMAJOR.MINOR.PATCH tag")
	}
	if (bundle.RuntimeVersion == "") != (bundle.RuntimeReference == "") ||
		(bundle.RuntimeVersion != "" && (!releaseTagPattern.MatchString(bundle.RuntimeVersion) ||
			!runtimeReferencePattern.MatchString(bundle.RuntimeReference))) {
		return installationConfig{}, errors.New("bundle runtime release selection must include a valid version and immutable reference")
	}
	if bundle.CloudflaredRequired && !connectors.Available() {
		return installationConfig{}, errors.New("this Aeris bundle requires a working cloudflared executable; run ./install-cloudflared.sh before installing")
	}
	if bundle.Resources != nil {
		if err := bundle.Resources.validate(); err != nil {
			return installationConfig{}, fmt.Errorf("invalid bundle resource defaults: %w", err)
		}
	}
	deployDir := filepath.Join(root, "deploy")
	info, err = os.Lstat(deployDir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return installationConfig{}, errors.New("bundle must contain a real deploy directory")
	}
	if err := validateTemplateSource(deployDir); err != nil {
		return installationConfig{}, fmt.Errorf("invalid bundle templates: %w", err)
	}
	credentials := filepath.Join(root, "credentials")
	info, err = os.Lstat(credentials)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return installationConfig{}, errors.New("bundle must contain a real credentials directory")
	}
	for _, name := range []string{"worker.crt", "worker.key", "ca.crt", "token"} {
		if err := requireRegular(filepath.Join(credentials, name), false); err != nil {
			return installationConfig{}, fmt.Errorf("invalid credentials: %w", err)
		}
	}
	token, err := os.ReadFile(filepath.Join(credentials, "token"))
	if err != nil {
		return installationConfig{}, fmt.Errorf("read token: %w", err)
	}
	tokenString := strings.TrimRight(string(token), "\r\n")
	if len(tokenString) < 32 || strings.ContainsAny(tokenString, " \t\r\n") {
		return installationConfig{}, errors.New("credentials/token must contain at least 32 non-whitespace characters")
	}
	if _, err := api.ServerTLS(bundle.Listen, filepath.Join(credentials, "worker.crt"), filepath.Join(credentials, "worker.key"), filepath.Join(credentials, "ca.crt")); err != nil {
		return installationConfig{}, fmt.Errorf("validate mutual-TLS credentials: %w", err)
	}
	if err := validateBundleCertificates(filepath.Join(credentials, "worker.crt"), filepath.Join(credentials, "ca.crt")); err != nil {
		return installationConfig{}, err
	}
	return installationConfig{
		Listen: bundle.Listen, Version: bundle.Version, Resources: bundle.Resources,
		RuntimeVersion: bundle.RuntimeVersion, RuntimeReference: bundle.RuntimeReference,
	}, nil
}

func validateBundleBinary(path string) error {
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return fmt.Errorf("aeris must be a Go executable for this target: %w", err)
	}
	settings := make(map[string]string, len(info.Settings))
	for _, setting := range info.Settings {
		settings[setting.Key] = setting.Value
	}
	if settings["GOOS"] != runtime.GOOS || settings["GOARCH"] != runtime.GOARCH {
		return fmt.Errorf("bundle aeris targets %s/%s; this host is %s/%s", settings["GOOS"], settings["GOARCH"], runtime.GOOS, runtime.GOARCH)
	}
	return nil
}

func validateListenAddress(address string) error {
	host, portText, err := net.SplitHostPort(address)
	if err != nil || (net.ParseIP(host) == nil && host != "localhost") {
		return errors.New("bundle listen must be an IP:port or localhost:port address")
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return errors.New("bundle listen port must be between 1 and 65535 (ports below 1024 may require elevated privileges)")
	}
	return nil
}

func validateListenPrivilege(address string) error {
	_, portText, _ := net.SplitHostPort(address)
	port, _ := strconv.Atoi(portText)
	if port >= 1024 || os.Geteuid() == 0 {
		return nil
	}
	if runtime.GOOS == "linux" {
		value, err := os.ReadFile("/proc/sys/net/ipv4/ip_unprivileged_port_start")
		if err == nil {
			threshold, parseErr := strconv.Atoi(strings.TrimSpace(string(value)))
			if parseErr == nil && port >= threshold {
				return nil
			}
		}
	}
	return fmt.Errorf("listener port %d is privileged for this user; choose a port >=1024 or have an administrator preconfigure unprivileged binding/reverse proxy before installing", port)
}

func requireRegular(path string, executable bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s must be a regular, non-symlink file", filepath.Base(path))
	}
	if executable && info.Mode().Perm()&0111 == 0 {
		return fmt.Errorf("%s must be executable", filepath.Base(path))
	}
	return nil
}

func detectContainerEngine() string {
	if _, err := exec.LookPath("docker"); err == nil {
		return "docker"
	}
	if _, err := exec.LookPath("podman"); err == nil {
		return "podman"
	}
	return "docker"
}

func ensureNewInstall(paths installPaths) error {
	return ensureNewInstallWithData(paths, false)
}

func ensureNewInstallWithData(paths installPaths, reuseData bool) error {
	for _, path := range []string{paths.root, paths.service, paths.updateService, paths.networkService, paths.networkTimer, paths.dockerDropIn, paths.credentials, paths.binLink} {
		if path == "" {
			continue
		}
		info, err := os.Lstat(path)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("refusing symlink at installation path %s", path)
			}
			return fmt.Errorf("installation already exists at %s; refusing to overwrite it", path)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect installation path %s: %w", path, err)
		}
	}
	if _, err := os.Lstat(paths.data); err == nil {
		if !reuseData {
			return fmt.Errorf("data path already exists at %s; use --reuse-data to validate and explicitly reattach an Aeris data directory", paths.data)
		}
		if err := sites.ValidateWorkerDataDirectory(paths.data); err != nil {
			return fmt.Errorf("cannot safely reattach data at %s: %w", paths.data, err)
		}
	} else if errors.Is(err, os.ErrNotExist) && reuseData {
		return fmt.Errorf("--reuse-data requires an existing Aeris data directory at %s", paths.data)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect data path %s: %w", paths.data, err)
	}
	return nil
}

func installBundle(bundleDir string, paths installPaths, config installationConfig) (returnErr error) {
	if err := ensureNewInstallWithData(paths, config.ReuseData); err != nil {
		return err
	}
	if config.ReuseData {
		maintenanceLock, err := sites.AcquireWorkerDataLock(paths.data)
		if err != nil {
			return fmt.Errorf("reserve existing Aeris data during reattachment: %w", err)
		}
		defer func() {
			returnErr = errors.Join(returnErr, maintenanceLock.Close())
		}()
		if err := sites.ValidateWorkerDataDirectory(paths.data); err != nil {
			return fmt.Errorf("existing data changed before reattachment: %w", err)
		}
	}
	parentMode := os.FileMode(0755)
	if paths.serviceOS == "darwin" {
		parentMode = 0700
	}
	if err := os.MkdirAll(filepath.Dir(paths.root), parentMode); err != nil {
		return fmt.Errorf("create installation parent: %w", err)
	}
	if paths.serviceOS == "darwin" {
		if err := privateDirectory(filepath.Dir(paths.root)); err != nil {
			return fmt.Errorf("macOS Aeris directory: %w", err)
		}
		if err := os.MkdirAll(filepath.Join(filepath.Dir(paths.root), "logs"), 0700); err != nil {
			return fmt.Errorf("create service log directory: %w", err)
		}
	}
	if err := os.Mkdir(paths.root, 0755); err != nil {
		return fmt.Errorf("create installation directory: %w", err)
	}
	cleanup := true
	dataCreated := false
	credentialsCreated, serviceCreated, updateServiceCreated := false, false, false
	networkServiceCreated, networkTimerCreated, dockerDropInCreated, commandCreated := false, false, false, false
	defer func() {
		if cleanup {
			if networkTimerCreated {
				_ = os.Remove(paths.networkTimer)
			}
			if networkServiceCreated {
				_ = os.Remove(paths.networkService)
			}
			if dockerDropInCreated {
				_ = os.Remove(paths.dockerDropIn)
				_ = os.Remove(filepath.Dir(paths.dockerDropIn))
			}
			if serviceCreated {
				_ = os.Remove(paths.service)
			}
			if updateServiceCreated {
				_ = os.Remove(paths.updateService)
			}
			if commandCreated {
				_ = os.Remove(paths.binLink)
			}
			if credentialsCreated {
				_ = os.RemoveAll(paths.credentials)
			}
			_ = os.RemoveAll(paths.root)
			if dataCreated {
				_ = os.Remove(paths.data)
			}
		}
	}()
	bundleRoot, err := filepath.Abs(bundleDir)
	if err != nil {
		return err
	}
	if err := copyRegularFile(filepath.Join(bundleRoot, "aeris"), filepath.Join(paths.root, "aeris"), 0755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(paths.credentials), 0755); err != nil {
		return fmt.Errorf("create credential parent: %w", err)
	}
	if err := os.Mkdir(paths.credentials, 0700); err != nil {
		return err
	}
	credentialsCreated = true
	for _, name := range []string{"worker.crt", "worker.key", "ca.crt", "token"} {
		if err := copyRegularFile(filepath.Join(bundleRoot, "credentials", name), filepath.Join(paths.credentials, name), 0600); err != nil {
			return err
		}
	}
	if err := copyTemplates(filepath.Join(bundleRoot, "deploy"), installedTemplatesDir(paths.root)); err != nil {
		return err
	}
	if !config.ReuseData {
		if err := os.MkdirAll(filepath.Dir(paths.data), 0755); err != nil {
			return fmt.Errorf("create data parent: %w", err)
		}
		if err := os.Mkdir(paths.data, 0700); err != nil {
			return fmt.Errorf("create private site data directory: %w", err)
		}
		dataCreated = true
		if err := privateDirectory(paths.data); err != nil {
			return err
		}
	}
	if err := writeInstallationConfig(paths.root, config); err != nil {
		return err
	}
	serviceContent, err := renderService(paths, config)
	if err != nil {
		return err
	}
	updateServiceContent, err := renderUpdateService(paths, config)
	if err != nil {
		return err
	}
	var networkServiceContent, networkTimerContent string
	if config.NetworkGuard != nil && paths.serviceOS == "linux" {
		networkServiceContent, err = renderNetworkGuardService(paths, config)
		if err != nil {
			return err
		}
		networkTimerContent, err = renderNetworkGuardTimer()
		if err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(paths.service), 0755); err != nil {
		return fmt.Errorf("create service directory: %w", err)
	}
	if err := writeServiceDefinition(paths.service, serviceContent); err != nil {
		return fmt.Errorf("write worker service file: %w", err)
	}
	serviceCreated = true
	if err := writeServiceDefinition(paths.updateService, updateServiceContent); err != nil {
		return fmt.Errorf("write update service file: %w", err)
	}
	updateServiceCreated = true
	if networkServiceContent != "" {
		if err := writeServiceDefinition(paths.networkService, networkServiceContent); err != nil {
			return fmt.Errorf("write network guard service: %w", err)
		}
		networkServiceCreated = true
		if err := writeServiceDefinition(paths.networkTimer, networkTimerContent); err != nil {
			return fmt.Errorf("write network guard timer: %w", err)
		}
		networkTimerCreated = true
	}
	if config.NetworkGuard != nil && paths.serviceOS == "linux" {
		dropIn, err := renderDockerNetworkGuardDropIn(paths, config)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(paths.dockerDropIn), 0755); err != nil {
			return fmt.Errorf("create Docker network guard directory: %w", err)
		}
		if err := applicationDirectory(filepath.Dir(paths.dockerDropIn)); err != nil {
			return fmt.Errorf("validate Docker network guard directory: %w", err)
		}
		if !rootOwnedPath(filepath.Dir(paths.dockerDropIn)) {
			return errors.New("Docker network guard directory must be root-owned and not writable by group or others")
		}
		if err := writeServiceDefinition(paths.dockerDropIn, dropIn); err != nil {
			return fmt.Errorf("install Docker network guard: %w", err)
		}
		dockerDropInCreated = true
	}
	if err := os.MkdirAll(filepath.Dir(paths.binLink), 0755); err != nil {
		return fmt.Errorf("create command directory: %w", err)
	}
	if err := os.Symlink(filepath.Join(paths.root, "aeris"), paths.binLink); err != nil {
		return fmt.Errorf("install CLI command at %s: %w", paths.binLink, err)
	}
	commandCreated = true
	cleanup = false
	return nil
}

func writeServiceDefinition(path, content string) error {
	if path == "" {
		return errors.New("update service path is not configured")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("create service directory: %w", err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	_, writeErr := file.WriteString(content)
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

func privateDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect private directory %s: %w", path, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("directory %s must be a private real directory (mode 0700)", path)
	}
	return nil
}

func copyRegularFile(source, destination string, mode os.FileMode) error {
	if err := requireRegular(source, false); err != nil {
		return err
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return fmt.Errorf("read %s: %w", filepath.Base(source), err)
	}
	if err := os.WriteFile(destination, data, mode); err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(destination), err)
	}
	if err := os.Chmod(destination, mode); err != nil {
		return fmt.Errorf("set permissions on %s: %w", filepath.Base(destination), err)
	}
	return nil
}

// installedTemplatesDir returns the environment template source of an installation.
func installedTemplatesDir(root string) string {
	return filepath.Join(root, "templates")
}

// validateTemplateSource checks that dir holds shared and per-app templates
// that assemble for every app this worker supports.
func validateTemplateSource(dir string) error {
	for _, name := range []string{stack.SharedDir, stack.AppsDir} {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s must be a real directory", name)
		}
	}
	files, err := stack.Load(dir)
	if err != nil {
		return err
	}
	if err := stack.Validate(files); err != nil {
		return err
	}
	available := stack.Apps(files)
	for _, id := range apps.IDs() {
		if !slices.Contains(available, id) {
			return fmt.Errorf("templates are missing app %s", id)
		}
	}
	return nil
}

// copyTemplates copies the shared and per-app template trees from source into
// a new destination directory.
func copyTemplates(source, destination string) error {
	if err := validateTemplateSource(source); err != nil {
		return err
	}
	for _, name := range []string{stack.SharedDir, stack.AppsDir} {
		if err := copyTree(filepath.Join(source, name), filepath.Join(destination, name)); err != nil {
			return err
		}
	}
	return nil
}

func copyTree(source, destination string) error {
	return filepath.WalkDir(source, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing template symlink %s", relative)
		}
		if entry.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refusing non-regular template file %s", relative)
		}
		mode := os.FileMode(0644)
		if info.Mode().Perm()&0111 != 0 {
			mode = 0755
		}
		if err := copyRegularFile(path, target, mode); err != nil {
			return err
		}
		return nil
	})
}

func writeInstallationConfig(root string, config installationConfig) error {
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	path := filepath.Join(root, "config.json")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return fmt.Errorf("create installation config: %w", err)
	}
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("write installation config: %w", err)
	}
	return nil
}

func loadInstallation() (installPaths, installationConfig, error) {
	paths, err := currentInstallPaths()
	if err != nil {
		return installPaths{}, installationConfig{}, err
	}
	if err := applicationDirectory(paths.root); err != nil {
		return installPaths{}, installationConfig{}, fmt.Errorf("no valid Aeris installation: %w", err)
	}
	path := filepath.Join(paths.root, "config.json")
	if err := requireRegular(path, false); err != nil {
		return installPaths{}, installationConfig{}, fmt.Errorf("no valid Aeris installation: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm()&0022 != 0 {
		return installPaths{}, installationConfig{}, errors.New("installation config must not be writable by group or others")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return installPaths{}, installationConfig{}, fmt.Errorf("read installation config: %w", err)
	}
	var config installationConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return installPaths{}, installationConfig{}, fmt.Errorf("decode installation config: %w", err)
	}
	if config.InstallDir != paths.root || config.DataDir != paths.data || config.CredentialsDir != paths.credentials {
		return installPaths{}, installationConfig{}, errors.New("installation paths do not match the Aeris layout")
	}
	config.Path = serviceSearchPath(config.Path)
	if config.Path == "" {
		return installPaths{}, installationConfig{}, errors.New("no directories are available on the worker service PATH")
	}
	if config.Home != "" && (!filepath.IsAbs(config.Home) || (paths.serviceOS != "darwin" && !rootOwnedPath(config.Home))) {
		return installPaths{}, installationConfig{}, errors.New("worker service HOME is invalid or unsafe")
	}
	if err := validateListenAddress(config.Listen); err != nil {
		return installPaths{}, installationConfig{}, fmt.Errorf("invalid installation config: %w", err)
	}
	if err := sites.ValidSSHConfiguration(config.SSHBindAddress, config.SSHPublicHost); err != nil {
		return installPaths{}, installationConfig{}, fmt.Errorf("invalid installation config: %w", err)
	}
	if err := sites.ValidSSHPolicy(config.SSHFirewallMode, config.SSHPortStart, config.SSHPortEnd); err != nil {
		return installPaths{}, installationConfig{}, fmt.Errorf("invalid installation config: %w", err)
	}
	if !releaseTagPattern.MatchString(config.Version) || (config.Engine != "docker" && config.Engine != "podman") {
		return installPaths{}, installationConfig{}, errors.New("installation config has an invalid version or container engine")
	}
	if (config.RuntimeVersion == "") != (config.RuntimeReference == "") ||
		(config.RuntimeVersion != "" && (!releaseTagPattern.MatchString(config.RuntimeVersion) ||
			!runtimeReferencePattern.MatchString(config.RuntimeReference))) {
		return installPaths{}, installationConfig{}, errors.New("installation config has an invalid runtime release selection")
	}
	if paths.serviceOS == "linux" {
		if config.Engine != "docker" || config.NetworkGuard == nil {
			return installPaths{}, installationConfig{}, errors.New("Linux worker installation is missing its enforced Docker network policy")
		}
		if err := validateSiteIDRange(config.SiteIDStart, config.SiteIDEnd); err != nil {
			return installPaths{}, installationConfig{}, fmt.Errorf("invalid installed environment ownership range: %w", err)
		}
		if _, err := networkguard.Transaction(*config.NetworkGuard); err != nil {
			return installPaths{}, installationConfig{}, fmt.Errorf("invalid installed network isolation configuration: %w", err)
		}
	}
	return paths, config, nil
}

func renderService(paths installPaths, config installationConfig) (string, error) {
	executable := filepath.Join(paths.root, "aeris")
	switch paths.serviceOS {
	case "linux":
		return "[Unit]\nDescription=Aeris Worker\nAfter=network-online.target docker.service\nWants=network-online.target docker.service\n\n[Service]\nType=simple\nUser=root\nExecStart=" + systemdQuote(executable) + " serve-installed\nRestart=on-failure\nRestartSec=5\n\n[Install]\nWantedBy=multi-user.target\n", nil
	case "darwin":
		var buffer bytes.Buffer
		buffer.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n<plist version=\"1.0\"><dict>\n")
		writePlistString(&buffer, "Label", workerLaunchLabel)
		buffer.WriteString("<key>ProgramArguments</key><array>")
		writePlistItem(&buffer, executable)
		writePlistItem(&buffer, "serve-installed")
		buffer.WriteString("</array>\n<key>RunAtLoad</key><true/><key>KeepAlive</key><true/>\n")
		log := filepath.Join(filepath.Dir(paths.root), "logs", "worker.log")
		writePlistString(&buffer, "StandardOutPath", log)
		writePlistString(&buffer, "StandardErrorPath", log)
		writePlistEnvironment(&buffer, config)
		buffer.WriteString("</dict></plist>\n")
		return buffer.String(), nil
	default:
		return "", fmt.Errorf("unsupported service platform %s", paths.serviceOS)
	}
}

func renderDockerNetworkGuardDropIn(paths installPaths, config installationConfig) (string, error) {
	if paths.serviceOS != "linux" || config.NetworkGuard == nil {
		return "", errors.New("Docker network guard requires a Linux worker installation")
	}
	executable := filepath.Join(paths.root, "aeris")
	return "[Service]\nExecStartPre=" + systemdQuote(executable) + " network-guard apply\n", nil
}

func renderNetworkGuardService(paths installPaths, config installationConfig) (string, error) {
	if paths.serviceOS != "linux" || config.NetworkGuard == nil {
		return "", errors.New("network policy service requires a Linux worker installation")
	}
	executable := filepath.Join(paths.root, "aeris")
	return "[Unit]\nDescription=Aeris host network policy reconciliation\nAfter=network-online.target\nWants=network-online.target\n\n[Service]\nType=oneshot\nUser=root\nEnvironment=PATH=" +
		systemdQuote(config.Path) + "\nExecStart=" + systemdQuote(executable) + " network-guard apply\n", nil
}

func renderNetworkGuardTimer() (string, error) {
	return "[Unit]\nDescription=Reconcile the Aeris host network policy\n\n[Timer]\nOnBootSec=5s\nOnUnitActiveSec=5s\nAccuracySec=1s\nUnit=aeris-networkguard.service\n\n[Install]\nWantedBy=timers.target\n", nil
}

func renderUpdateService(paths installPaths, config installationConfig) (string, error) {
	executable := filepath.Join(paths.root, "aeris")
	switch paths.serviceOS {
	case "linux":
		return "[Unit]\nDescription=Aeris Worker Update Runner\nAfter=network-online.target\nWants=network-online.target\n\n[Service]\nType=oneshot\nUser=root\nEnvironment=PATH=" + systemdQuote(config.Path) + "\nEnvironment=HOME=" + systemdQuote(config.Home) + "\nExecStart=" + systemdQuote(executable) + " update-executor\nTimeoutStartSec=0\n\n[Install]\nWantedBy=multi-user.target\n", nil
	case "darwin":
		var buffer bytes.Buffer
		buffer.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n<plist version=\"1.0\"><dict>\n")
		writePlistString(&buffer, "Label", workerUpdateLaunchLabel)
		buffer.WriteString("<key>ProgramArguments</key><array>")
		writePlistItem(&buffer, executable)
		writePlistItem(&buffer, "update-executor")
		buffer.WriteString("</array>\n<key>RunAtLoad</key><true/><key>KeepAlive</key><false/>\n")
		log := filepath.Join(filepath.Dir(paths.root), "logs", "worker-update.log")
		writePlistString(&buffer, "StandardOutPath", log)
		writePlistString(&buffer, "StandardErrorPath", log)
		writePlistEnvironment(&buffer, config)
		buffer.WriteString("</dict></plist>\n")
		return buffer.String(), nil
	default:
		return "", fmt.Errorf("unsupported service platform %s", paths.serviceOS)
	}
}

func systemdQuote(value string) string {
	value = strings.ReplaceAll(value, "%", "%%")
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `"`, `\"`)
	return `"` + value + `"`
}

func writePlistString(buffer *bytes.Buffer, key, value string) {
	buffer.WriteString("<key>" + key + "</key>")
	writePlistItem(buffer, value)
}

func writePlistEnvironment(buffer *bytes.Buffer, config installationConfig) {
	buffer.WriteString("<key>EnvironmentVariables</key><dict>")
	writePlistString(buffer, "HOME", config.Home)
	writePlistString(buffer, "PATH", config.Path)
	buffer.WriteString("</dict>\n")
}

func writePlistItem(buffer *bytes.Buffer, value string) {
	buffer.WriteString("<string>")
	_ = xml.EscapeText(buffer, []byte(value))
	buffer.WriteString("</string>\n")
}

func confirm(input io.Reader, output io.Writer, prompt, expected string) bool {
	fmt.Fprint(output, prompt)
	line, err := readInputLine(input)
	if err != nil {
		return false
	}
	return strings.TrimSpace(line) == expected
}

func readInputLine(input io.Reader) (string, error) {
	var line strings.Builder
	for line.Len() <= 4096 {
		var character [1]byte
		_, err := io.ReadFull(input, character[:])
		if err != nil {
			return "", err
		}
		if character[0] == '\n' {
			return line.String(), nil
		}
		line.WriteByte(character[0])
	}
	return "", errors.New("input line is too long")
}

func runInstalledService(args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintf(stderr, "Error: unexpected run argument %q\n", args[0])
		return 2
	}
	paths, config, err := loadInstallation()
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	if err := serviceStart(context.Background(), paths, execService); err != nil {
		fmt.Fprintf(stderr, "Error starting Aeris service: %v\n", err)
		return 1
	}
	if err := waitForWorker(context.Background(), paths, config, initialWorkerReadinessTimeout(config)); err != nil {
		fmt.Fprintf(stderr, "Error confirming Aeris service readiness: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "Aeris worker service is running and accepting connections.")
	return 0
}

func stopInstalledService(args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintf(stderr, "Error: unexpected stop argument %q\n", args[0])
		return 2
	}
	paths, _, err := loadInstallation()
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	if err := serviceStop(context.Background(), paths, execService); err != nil {
		fmt.Fprintf(stderr, "Error stopping Aeris service: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "Aeris worker service stopped.")
	return 0
}

func serveInstalled(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintf(stderr, "Error: unexpected serve-installed argument %q\n", args[0])
		return 2
	}
	paths, config, err := loadInstallation()
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	if version != config.Version {
		fmt.Fprintf(stderr, "Error: installed executable reports %s but installation config expects %s\n", version, config.Version)
		return 1
	}
	if err := resumePendingUpdate(ctx, paths); err != nil {
		fmt.Fprintf(stderr, "Warning: unable to resume a pending update: %v\n", err)
	}
	values := map[string]string{
		"AERIS_DATA_DIR":         config.DataDir,
		"AERIS_INSTALL_DIR":      config.InstallDir,
		"AERIS_TEMPLATES_DIR":    installedTemplatesDir(paths.root),
		"AERIS_CONTAINER_ENGINE": config.Engine,
		"AERIS_API_TOKEN_FILE":   filepath.Join(config.CredentialsDir, "token"),
		"AERIS_TLS_CERT":         filepath.Join(config.CredentialsDir, "worker.crt"),
		"AERIS_TLS_KEY":          filepath.Join(config.CredentialsDir, "worker.key"),
		"AERIS_TLS_CLIENT_CA":    filepath.Join(config.CredentialsDir, "ca.crt"),
	}
	for name, value := range values {
		if err := os.Setenv(name, value); err != nil {
			fmt.Fprintf(stderr, "Error configuring %s: %v\n", name, err)
			return 1
		}
	}
	if paths.serviceOS == "linux" {
		if err := os.Setenv("AERIS_SITE_ID_START", strconv.FormatUint(uint64(config.SiteIDStart), 10)); err != nil {
			fmt.Fprintf(stderr, "Error configuring environment identity range: %v\n", err)
			return 1
		}
		if err := os.Setenv("AERIS_SITE_ID_END", strconv.FormatUint(uint64(config.SiteIDEnd), 10)); err != nil {
			fmt.Fprintf(stderr, "Error configuring environment identity range: %v\n", err)
			return 1
		}
		if err := os.Setenv("AERIS_NETWORKGUARD_ENABLED", "true"); err != nil {
			fmt.Fprintf(stderr, "Error enabling network policy: %v\n", err)
			return 1
		}
		if err := os.Setenv("AERIS_NETWORKGUARD_UPLINKS", strings.Join(config.NetworkGuard.Uplinks, ",")); err != nil {
			fmt.Fprintf(stderr, "Error configuring network uplinks: %v\n", err)
			return 1
		}
		protected := make([]string, len(config.NetworkGuard.ProtectedSubnets))
		for i, prefix := range config.NetworkGuard.ProtectedSubnets {
			protected[i] = prefix.String()
		}
		if err := os.Setenv("AERIS_NETWORKGUARD_PROTECTED_SUBNETS", strings.Join(protected, ",")); err != nil {
			fmt.Fprintf(stderr, "Error configuring protected subnets: %v\n", err)
			return 1
		}
		if err := os.Setenv("AERIS_CONTAINER_RUNTIME", "runsc"); err != nil {
			fmt.Fprintf(stderr, "Error selecting gVisor runtime: %v\n", err)
			return 1
		}
		if err := os.Setenv("AERIS_DNS_ENABLED", "true"); err != nil {
			fmt.Fprintf(stderr, "Error enabling managed DNS isolation: %v\n", err)
			return 1
		}
		if err := os.Setenv("AERIS_WORKER_BINARY", filepath.Join(config.InstallDir, "aeris")); err != nil {
			fmt.Fprintf(stderr, "Error configuring managed DNS binary: %v\n", err)
			return 1
		}
		if err := checkDockerRuntime(ctx, config, "runsc"); err != nil {
			fmt.Fprintf(stderr, "Error verifying the gVisor runtime: %v\n", err)
			return 1
		}
		if err := applyInstalledNetworkGuard(ctx, config); err != nil {
			fmt.Fprintf(stderr, "Error applying network isolation policy: %v\n", err)
			return 1
		}
	}
	if err := configureServiceEnvironment(config); err != nil {
		fmt.Fprintf(stderr, "Error configuring service environment: %v\n", err)
		return 1
	}
	_ = os.Unsetenv("AERIS_API_TOKEN")
	return runServer(ctx, []string{"--listen", config.Listen}, stdout, stderr)
}

func execService(ctx context.Context, name string, args ...string) error {
	return runServiceProcess(ctx, name, args, os.Stdout, os.Stderr)
}

func runServiceProcess(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
	command := exec.CommandContext(ctx, name, args...)
	if name == "launchctl" && len(args) > 0 && args[0] == "print" {
		output, err := command.CombinedOutput()
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() == 113 {
				return err
			}
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output)))
		}
		return nil
	}
	command.Stdout, command.Stderr = stdout, stderr
	return command.Run()
}

func serviceStart(ctx context.Context, paths installPaths, run serviceExecutor) error {
	switch paths.serviceOS {
	case "linux":
		if err := runServiceCommand(ctx, paths, run, "systemctl", "daemon-reload"); err != nil {
			return fmt.Errorf("reload systemd units: %w", err)
		}
		if err := runServiceCommand(ctx, paths, run, "systemctl", "enable", workerUpdateServiceName+".service"); err != nil {
			return fmt.Errorf("enable update recovery service: %w", err)
		}
		if paths.networkTimer != "" {
			if err := runServiceCommand(ctx, paths, run, "systemctl", "enable", "--now", "aeris-networkguard.timer"); err != nil {
				return fmt.Errorf("enable network policy reconciliation: %w", err)
			}
		}
		return runServiceCommand(ctx, paths, run, "systemctl", "enable", "--now", workerServiceName+".service")
	case "darwin":
		domain, err := launchDomain()
		if err != nil {
			return err
		}
		updateService := domain + "/" + workerUpdateLaunchLabel
		if err := runServiceCommand(ctx, paths, run, "launchctl", "enable", updateService); err != nil {
			return fmt.Errorf("enable update recovery daemon: %w", err)
		}
		if loaded, err := launchdJobLoaded(ctx, paths, run, updateService); err != nil {
			return err
		} else if !loaded {
			if err := runServiceCommand(ctx, paths, run, "launchctl", "bootstrap", domain, paths.updateService); err != nil {
				return fmt.Errorf("bootstrap update recovery daemon: %w", err)
			}
		}
		if err := runServiceCommand(ctx, paths, run, "launchctl", "enable", domain+"/"+workerLaunchLabel); err != nil {
			return fmt.Errorf("enable launchd service: %w", err)
		}
		if running, err := launchdRunning(ctx, domain, func(ctx context.Context, name string, args ...string) error {
			return runServiceCommand(ctx, paths, run, name, args...)
		}); err != nil {
			return err
		} else if running {
			return nil
		}
		return runServiceCommand(ctx, paths, run, "launchctl", "bootstrap", domain, paths.service)
	default:
		return fmt.Errorf("unsupported service platform %s", paths.serviceOS)
	}
}

func serviceDisable(ctx context.Context, paths installPaths, run serviceExecutor) error {
	switch paths.serviceOS {
	case "linux":
		if err := runServiceCommand(ctx, paths, run, "systemctl", "stop", workerUpdateServiceName+".service"); err != nil {
			return fmt.Errorf("stop update recovery service: %w", err)
		}
		if err := runServiceCommand(ctx, paths, run, "systemctl", "disable", workerUpdateServiceName+".service"); err != nil {
			return fmt.Errorf("disable update recovery service: %w", err)
		}
		if err := serviceStop(ctx, paths, run); err != nil {
			return err
		}
		return runServiceCommand(ctx, paths, run, "systemctl", "disable", workerServiceName+".service")
	case "darwin":
		domain, err := launchDomain()
		if err != nil {
			return err
		}
		updateLabel := domain + "/" + workerUpdateLaunchLabel
		if loaded, err := launchdJobLoaded(ctx, paths, run, updateLabel); err != nil {
			return err
		} else if loaded {
			if err := runServiceCommand(ctx, paths, run, "launchctl", "bootout", updateLabel); err != nil {
				return fmt.Errorf("stop update recovery daemon: %w", err)
			}
		}
		if err := runServiceCommand(ctx, paths, run, "launchctl", "disable", updateLabel); err != nil {
			return fmt.Errorf("disable update recovery daemon: %w", err)
		}
		if err := serviceStop(ctx, paths, run); err != nil {
			return err
		}
		return runServiceCommand(ctx, paths, run, "launchctl", "disable", domain+"/"+workerLaunchLabel)
	default:
		return fmt.Errorf("unsupported service platform %s", paths.serviceOS)
	}
}

func serviceStop(ctx context.Context, paths installPaths, run serviceExecutor) error {
	switch paths.serviceOS {
	case "linux":
		err := runServiceCommand(ctx, paths, run, "systemctl", "is-active", workerServiceName+".service")
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && (exitErr.ExitCode() == 3 || exitErr.ExitCode() == 4) {
				return nil
			}
			return fmt.Errorf("check systemd user service: %w", err)
		}
		return runServiceCommand(ctx, paths, run, "systemctl", "stop", workerServiceName+".service")
	case "darwin":
		domain, err := launchDomain()
		if err != nil {
			return err
		}
		if running, err := launchdRunning(ctx, domain, func(ctx context.Context, name string, args ...string) error {
			return runServiceCommand(ctx, paths, run, name, args...)
		}); err != nil {
			return err
		} else if !running {
			return nil
		}
		return runServiceCommand(ctx, paths, run, "launchctl", "bootout", domain+"/"+workerLaunchLabel)
	default:
		return fmt.Errorf("unsupported service platform %s", paths.serviceOS)
	}
}

func launchDomain() (string, error) {
	if runtime.GOOS == "darwin" {
		if os.Geteuid() == 0 {
			return "", errors.New("macOS worker services must run as the signed-in user")
		}
		return "gui/" + strconv.Itoa(os.Getuid()), nil
	}
	return "system", nil
}

func runServiceCommand(ctx context.Context, paths installPaths, run serviceExecutor, name string, args ...string) error {
	if !paths.sudo {
		return run(ctx, name, args...)
	}
	elevated := append([]string{name}, args...)
	return run(ctx, "sudo", elevated...)
}

func launchdRunning(ctx context.Context, domain string, run serviceExecutor) (bool, error) {
	return launchdJobLoaded(ctx, installPaths{}, run, domain+"/"+workerLaunchLabel)
}

func launchdJobLoaded(ctx context.Context, paths installPaths, run serviceExecutor, label string) (bool, error) {
	check := func(ctx context.Context, name string, args ...string) error {
		if paths.serviceOS == "" {
			return run(ctx, name, args...)
		}
		return runServiceCommand(ctx, paths, run, name, args...)
	}
	if err := check(ctx, "launchctl", "print", label); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 113 {
			return false, nil
		}
		return false, fmt.Errorf("inspect launchd service: %w", err)
	}
	return true, nil
}

func runUpdate(ctx context.Context, args []string, input io.Reader, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("update", flag.ContinueOnError)
	flags.SetOutput(stderr)
	tagFlag := flags.String("tag", "", "immutable GitHub version tag (for example v1.2.3)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintf(stderr, "Error: unexpected update argument %q\n", flags.Arg(0))
		return 2
	}
	tag := *tagFlag
	if tag == "" {
		fmt.Fprint(stdout, "Version tag to build (vMAJOR.MINOR.PATCH): ")
		line, err := readInputLine(input)
		if err != nil {
			fmt.Fprintf(stderr, "Error reading version tag: %v\n", err)
			return 1
		}
		tag = strings.TrimSpace(line)
	}
	if !releaseTagPattern.MatchString(tag) {
		fmt.Fprintln(stderr, "Error: specify a fixed semantic version tag such as v1.2.3; branches and moving refs are not accepted")
		return 2
	}
	if err := requireRoot("update"); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	paths, config, err := loadInstallation()
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	updateState, err := readUpdateState(paths.root)
	if err != nil {
		fmt.Fprintf(stderr, "Error checking remote update state: %v\n", err)
		return 1
	}
	if updateState.State == "accepted" || updateState.State == "running" {
		fmt.Fprintf(stderr, "Error: update %s is %s; wait for its durable outcome before running a local update.\n", updateState.Version, updateState.State)
		return 1
	}
	if config.Version == tag {
		fmt.Fprintf(stdout, "Aeris %s is already installed.\n", tag)
		return 0
	}
	if running, err := installedServiceRunning(ctx, paths); err != nil {
		fmt.Fprintf(stderr, "Error checking worker service state: %v\n", err)
		return 1
	} else if running {
		fmt.Fprintf(stderr, "Error: stop the worker with `%s stop` before updating.\n", filepath.Join(paths.root, "aeris"))
		return 1
	}
	if running, err := sites.WorkerIsRunning(config.DataDir); err != nil {
		fmt.Fprintf(stderr, "Error checking worker process state: %v\n", err)
		return 1
	} else if running {
		fmt.Fprintln(stderr, "Error: stop the active worker process before updating.")
		return 1
	}
	fmt.Fprintf(stdout, "Build Aeris %s and its matching environment templates from %s. Configuration, credentials and site data will be preserved.\n", tag, sourceRepository)
	if !confirm(input, stdout, "Type 'update "+tag+"' to continue: ", "update "+tag) {
		fmt.Fprintln(stderr, "Update cancelled.")
		return 1
	}
	previousConfig := config
	config.Version = tag
	maintenanceLock, err := sites.AcquireWorkerDataLock(previousConfig.DataDir)
	if err != nil {
		fmt.Fprintf(stderr, "Error reserving worker data during update: %v\n", err)
		return 1
	}
	update, err := buildTaggedRelease(ctx, paths.root, tag, config)
	lockErr := maintenanceLock.Close()
	if err != nil {
		fmt.Fprintf(stderr, "Error building Aeris %s: %v\n", tag, errors.Join(err, lockErr))
		return 1
	}
	if lockErr != nil {
		rollbackErr := update.Rollback()
		if rollbackErr == nil {
			_ = update.Finalize()
		} else {
			fmt.Fprintf(stderr, "Update rollback files retained at %s.\n", update.workspace)
		}
		fmt.Fprintf(stderr, "Error releasing worker data lock; update restoration attempted: %v\n", errors.Join(lockErr, rollbackErr))
		return 1
	}
	startErr := serviceStart(ctx, paths, execService)
	if startErr == nil {
		startErr = waitForWorker(ctx, paths, config, 20*time.Second)
	}
	if startErr != nil {
		disableErr := serviceDisable(ctx, paths, execService)
		if disableErr != nil {
			fmt.Fprintf(stderr, "Error stopping the failed update; rollback workspace retained at %s: %v\n", update.workspace, errors.Join(startErr, disableErr))
			return 1
		}
		rollbackErr := update.Rollback()
		if rollbackErr == nil {
			_ = update.Finalize()
			restartErr := serviceStart(ctx, paths, execService)
			if restartErr == nil {
				restartErr = waitForWorker(ctx, paths, previousConfig, 20*time.Second)
			}
			startErr = errors.Join(startErr, restartErr)
		} else {
			startErr = errors.Join(startErr, rollbackErr)
			fmt.Fprintf(stderr, "Rollback backups retained at %s.\n", update.workspace)
		}
		fmt.Fprintf(stderr, "Error starting updated worker; previous installation restoration attempted: %v\n", startErr)
		return 1
	}
	if err := update.Finalize(); err != nil {
		fmt.Fprintf(stderr, "Warning: Aeris %s is running, but update backup cleanup failed: %v\n", tag, err)
	}
	fmt.Fprintf(stdout, "Updated Aeris to %s; the worker service is running.\n", tag)
	return 0
}

func installedServiceRunning(ctx context.Context, paths installPaths) (bool, error) {
	return serviceRunning(ctx, paths, execService)
}

func serviceRunning(ctx context.Context, paths installPaths, run serviceExecutor) (bool, error) {
	if paths.serviceOS == "darwin" {
		domain, err := launchDomain()
		if err != nil {
			return false, err
		}
		return launchdRunning(ctx, domain, func(ctx context.Context, name string, args ...string) error {
			return runServiceCommand(ctx, paths, run, name, args...)
		})
	}
	if paths.serviceOS != "linux" {
		return false, fmt.Errorf("unsupported service platform %s", paths.serviceOS)
	}
	err := runServiceCommand(ctx, paths, run, "systemctl", "is-active", workerServiceName+".service")
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && (exitErr.ExitCode() == 3 || exitErr.ExitCode() == 4) {
		return false, nil
	}
	return false, err
}

func waitForWorker(ctx context.Context, paths installPaths, config installationConfig, timeout time.Duration) error {
	return waitForWorkerWith(ctx, paths, config, timeout, func(ctx context.Context, paths installPaths) (bool, error) {
		return serviceRunning(ctx, paths, execService)
	})
}

func waitForWorkerWith(ctx context.Context, paths installPaths, config installationConfig, timeout time.Duration, checkService func(context.Context, installPaths) (bool, error)) error {
	host, port, err := net.SplitHostPort(config.Listen)
	if err != nil {
		return fmt.Errorf("invalid worker listen address: %w", err)
	}
	switch host {
	case "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	address := net.JoinHostPort(host, port)
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		running, serviceErr := checkService(ctx, paths)
		if serviceErr != nil {
			lastErr = serviceErr
		} else if !running {
			lastErr = errors.New("service manager does not report Aeris as active")
		} else {
			identityErr := verifyWorkerTLSIdentity(ctx, address,
				filepath.Join(paths.credentials, "worker.crt"),
				filepath.Join(paths.credentials, "ca.crt"))
			if identityErr == nil {
				return nil
			}
			if errors.Is(identityErr, errWorkerTLSIdentityMismatch) {
				return fmt.Errorf("worker readiness check failed: %w", identityErr)
			}
			lastErr = identityErr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("service did not become active and listen at %s within %s: %w", address, timeout, lastErr)
}

func verifyWorkerTLSIdentity(ctx context.Context, address, certificatePath, caPath string) error {
	if err := validateBundleCertificates(certificatePath, caPath); err != nil {
		return fmt.Errorf("validate installed worker TLS identity: %w", err)
	}
	certPEM, err := os.ReadFile(certificatePath)
	if err != nil {
		return fmt.Errorf("read installed worker certificate: %w", err)
	}
	certificates, err := parseCertificatePEM(certPEM, "worker.crt")
	if err != nil || len(certificates) == 0 {
		return errors.Join(errors.New("installed worker certificate is missing"), err)
	}
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		return fmt.Errorf("read installed worker CA: %w", err)
	}
	cas, err := parseCertificatePEM(caPEM, "ca.crt")
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	for _, certificate := range cas {
		roots.AddCert(certificate)
	}
	expected := certificates[0]
	intermediates := x509.NewCertPool()
	for _, certificate := range certificates[1:] {
		intermediates.AddCert(certificate)
	}
	var identityVerified bool
	var verificationErr error
	connection, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", address)
	if err != nil {
		return fmt.Errorf("connect to worker listener: %w", err)
	}
	defer connection.Close()
	_ = connection.SetDeadline(time.Now().Add(2 * time.Second))
	tlsConnection := tls.Client(connection, &tls.Config{
		MinVersion: tls.VersionTLS12,
		// Pin the provisioned leaf because the listener address may be 0.0.0.0,
		// not the DNS name in the portal-facing certificate.
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 || !bytes.Equal(state.PeerCertificates[0].Raw, expected.Raw) {
				verificationErr = errWorkerTLSIdentityMismatch
				return verificationErr
			}
			if _, err := state.PeerCertificates[0].Verify(x509.VerifyOptions{
				Roots: roots, Intermediates: intermediates,
				KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			}); err != nil {
				verificationErr = fmt.Errorf("%w: installed certificate chain failed verification: %v", errWorkerTLSIdentityMismatch, err)
				return verificationErr
			}
			identityVerified = true
			return nil
		},
	})
	handshakeErr := tlsConnection.Handshake()
	_ = tlsConnection.Close()
	// Mutual TLS requires a portal certificate that is deliberately not in the
	// bundle. The server certificate is verified before the expected client-auth
	// rejection, which is sufficient for this local listener identity check.
	if identityVerified {
		return nil
	}
	if verificationErr != nil {
		return verificationErr
	}
	if handshakeErr != nil {
		return fmt.Errorf("TLS listener identity handshake: %w", handshakeErr)
	}
	return errors.New("TLS listener did not provide a worker certificate")
}

func buildTaggedRelease(ctx context.Context, root, tag string, config installationConfig) (*installationUpdate, error) {
	if err := updatePrerequisites(config); err != nil {
		return nil, err
	}
	work, err := os.MkdirTemp(root, ".update-"+tag+"-")
	if err != nil {
		return nil, fmt.Errorf("create private update workspace: %w", err)
	}
	removeWorkspace := true
	defer func() {
		if removeWorkspace {
			_ = os.RemoveAll(work)
		}
	}()
	source := filepath.Join(work, "source")
	gitPath, err := findServiceExecutable("git", config.Path)
	if err != nil {
		return nil, errors.New("git is required in the worker service PATH to fetch a tagged source release")
	}
	gitEnvironment := remoteUpdateEnvironment(config)
	clone := exec.CommandContext(ctx, gitPath, "clone", "--depth", "1", "--single-branch", "--branch", tag, sourceRepository, source)
	clone.Env = gitEnvironment
	var output bytes.Buffer
	clone.Stdout, clone.Stderr = &output, &output
	if err := clone.Run(); err != nil {
		return nil, fmt.Errorf("fetch exact source tag %s: %w: %s", tag, err, strings.TrimSpace(output.String()))
	}
	verify := exec.CommandContext(ctx, gitPath, "-C", source, "rev-parse", "--verify", "refs/tags/"+tag+"^{}")
	verify.Env = gitEnvironment
	output.Reset()
	verify.Stdout, verify.Stderr = &output, &output
	if err := verify.Run(); err != nil {
		return nil, fmt.Errorf("source checkout did not contain exact tag %s: %w", tag, err)
	}
	tagCommit := strings.TrimSpace(output.String())
	head := exec.CommandContext(ctx, gitPath, "-C", source, "rev-parse", "HEAD")
	head.Env = gitEnvironment
	output.Reset()
	head.Stdout, head.Stderr = &output, &output
	if err := head.Run(); err != nil || strings.TrimSpace(output.String()) != tagCommit {
		return nil, fmt.Errorf("source checkout does not match exact tag %s", tag)
	}
	binaryPath := filepath.Join(work, "aeris")
	goPath, err := findServiceExecutable("go", config.Path)
	if err != nil {
		return nil, errors.New("Go 1.22 or later is required in the worker service PATH to build a tagged source release")
	}
	cache := filepath.Join(root, ".update-cache")
	if err := os.MkdirAll(cache, 0700); err != nil {
		return nil, fmt.Errorf("create private Go update cache: %w", err)
	}
	if err := os.Chmod(cache, 0700); err != nil {
		return nil, fmt.Errorf("secure Go update cache: %w", err)
	}
	build := exec.CommandContext(ctx, goPath, "build", "-trimpath", "-ldflags", "-X github.com/mirror-and-mountain/aeris-worker/internal/cli.version="+tag, "-o", binaryPath, "./cmd/aeris")
	build.Dir = source
	build.Env = append(remoteUpdateEnvironment(config), "GOCACHE="+filepath.Join(cache, "build"), "GOMODCACHE="+filepath.Join(cache, "modules"))
	output.Reset()
	build.Stdout, build.Stderr = &output, &output
	if err := build.Run(); err != nil {
		return nil, fmt.Errorf("compile source tag %s: %w: %s", tag, err, strings.TrimSpace(output.String()))
	}
	if err := os.Chmod(binaryPath, 0755); err != nil {
		return nil, fmt.Errorf("make update executable: %w", err)
	}
	stagedTemplates := filepath.Join(work, "templates")
	if err := copyTemplates(filepath.Join(source, "deploy"), stagedTemplates); err != nil {
		return nil, fmt.Errorf("stage tagged environment templates: %w", err)
	}
	update, err := replaceInstallationArtifacts(root, work, binaryPath, stagedTemplates, config)
	if err != nil {
		var recoveryErr updateRecoveryError
		if errors.As(err, &recoveryErr) {
			removeWorkspace = false
			return nil, fmt.Errorf("%w; recovery files retained at %s", err, work)
		}
		return nil, err
	}
	removeWorkspace = false
	return update, nil
}

type updateRecoveryError struct {
	err error
}

func (e updateRecoveryError) Error() string { return e.err.Error() }
func (e updateRecoveryError) Unwrap() error { return e.err }

type installationUpdate struct {
	root, workspace         string
	oldBinary, oldTemplates string
	oldConfig, configPath   string
}

func replaceInstallationArtifacts(root, workspace, stagedBinary, stagedTemplates string, config installationConfig) (*installationUpdate, error) {
	targetBinary := filepath.Join(root, "aeris")
	targetTemplates := installedTemplatesDir(root)
	if err := requireRegular(targetBinary, true); err != nil {
		return nil, fmt.Errorf("inspect installed executable: %w", err)
	}
	if err := applicationDirectory(targetTemplates); err != nil {
		return nil, fmt.Errorf("inspect installed environment templates: %w", err)
	}
	if err := requireRegular(filepath.Join(root, "config.json"), false); err != nil {
		return nil, fmt.Errorf("inspect installation config: %w", err)
	}
	if err := requireRegular(stagedBinary, true); err != nil {
		return nil, fmt.Errorf("inspect staged executable: %w", err)
	}
	if err := applicationDirectory(stagedTemplates); err != nil {
		return nil, fmt.Errorf("inspect staged environment templates: %w", err)
	}
	if err := filepath.WalkDir(stagedTemplates, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || (!entry.IsDir() && !info.Mode().IsRegular()) {
			return fmt.Errorf("staged templates contain an unsafe entry: %s", path)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("validate staged environment templates: %w", err)
	}

	oldBinary := filepath.Join(workspace, "previous-aeris")
	oldTemplates := filepath.Join(workspace, "previous-templates")
	oldConfig := filepath.Join(workspace, "previous-config.json")
	configPath := filepath.Join(root, "config.json")
	configData, err := os.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("read previous installation config: %w", err)
	}
	configInfo, err := os.Stat(configPath)
	if err != nil {
		return nil, fmt.Errorf("inspect previous installation config: %w", err)
	}
	if err := os.WriteFile(oldConfig, configData, configInfo.Mode().Perm()); err != nil {
		return nil, fmt.Errorf("back up previous installation config: %w", err)
	}
	movedBinary, movedTemplates := false, false
	installedBinary, installedTemplates := false, false
	rollback := func(cause error) (*installationUpdate, error) {
		var rollbackErr error
		if installedTemplates {
			rollbackErr = errors.Join(rollbackErr, os.RemoveAll(targetTemplates))
		}
		if installedBinary {
			rollbackErr = errors.Join(rollbackErr, os.Remove(targetBinary))
		}
		if movedTemplates {
			rollbackErr = errors.Join(rollbackErr, os.Rename(oldTemplates, targetTemplates))
		}
		if movedBinary {
			rollbackErr = errors.Join(rollbackErr, os.Rename(oldBinary, targetBinary))
		}
		if rollbackErr != nil {
			return nil, updateRecoveryError{err: errors.Join(cause, fmt.Errorf("restore previous installation: %w", rollbackErr))}
		}
		return nil, cause
	}
	if err := os.Rename(targetBinary, oldBinary); err != nil {
		return nil, fmt.Errorf("stage previous executable for rollback: %w", err)
	}
	movedBinary = true
	if err := os.Rename(targetTemplates, oldTemplates); err != nil {
		return rollback(fmt.Errorf("stage previous environment templates for rollback: %w", err))
	}
	movedTemplates = true
	if err := os.Rename(stagedBinary, targetBinary); err != nil {
		return rollback(fmt.Errorf("install updated executable: %w", err))
	}
	installedBinary = true
	if err := os.Rename(stagedTemplates, targetTemplates); err != nil {
		return rollback(fmt.Errorf("install updated environment templates: %w", err))
	}
	installedTemplates = true
	if err := replaceInstallationConfig(root, config); err != nil {
		return rollback(fmt.Errorf("record updated version: %w", err))
	}
	return &installationUpdate{
		root: root, workspace: workspace, oldBinary: oldBinary,
		oldTemplates: oldTemplates, oldConfig: oldConfig, configPath: configPath,
	}, nil
}

func (update *installationUpdate) Rollback() error {
	if update == nil {
		return errors.New("no installation update to roll back")
	}
	targetBinary := filepath.Join(update.root, "aeris")
	targetTemplates := installedTemplatesDir(update.root)
	var rollbackErr error
	if err := os.RemoveAll(targetTemplates); err != nil {
		rollbackErr = errors.Join(rollbackErr, err)
	}
	if err := os.Remove(targetBinary); err != nil && !errors.Is(err, os.ErrNotExist) {
		rollbackErr = errors.Join(rollbackErr, err)
	}
	if err := os.Remove(update.configPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		rollbackErr = errors.Join(rollbackErr, err)
	}
	for _, path := range []struct{ source, target string }{
		{update.oldBinary, targetBinary},
		{update.oldTemplates, targetTemplates},
		{update.oldConfig, update.configPath},
	} {
		if err := os.Rename(path.source, path.target); err != nil {
			rollbackErr = errors.Join(rollbackErr, fmt.Errorf("restore %s: %w", filepath.Base(path.target), err))
		}
	}
	if rollbackErr != nil {
		return updateRecoveryError{err: rollbackErr}
	}
	return nil
}

func (update *installationUpdate) Finalize() error {
	if update == nil {
		return errors.New("no installation update to finalize")
	}
	return os.RemoveAll(update.workspace)
}

func replaceInstallationConfig(root string, config installationConfig) error {
	configPath := filepath.Join(root, "config.json")
	info, err := os.Lstat(configPath)
	if err != nil {
		return fmt.Errorf("inspect existing installation config: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("installation config must be a regular, non-symlink file")
	}
	mode := info.Mode().Perm()
	if mode&0022 != 0 {
		return errors.New("installation config is writable by group or others")
	}
	mode = (mode &^ 0111) | 0444
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	file, err := os.CreateTemp(root, ".config-")
	if err != nil {
		return fmt.Errorf("stage installation config: %w", err)
	}
	path := file.Name()
	defer os.Remove(path)
	if err := file.Chmod(mode); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return fmt.Errorf("write installation config: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close installation config: %w", err)
	}
	if err := os.Rename(path, configPath); err != nil {
		return fmt.Errorf("replace installation config: %w", err)
	}
	return nil
}

func runDecommission(ctx context.Context, args []string, input io.Reader, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintf(stderr, "Error: unexpected decommission argument %q\n", args[0])
		return 2
	}
	if err := requireRoot("decommission"); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	paths, config, err := loadInstallation()
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	if err := configureServiceEnvironment(config); err != nil {
		fmt.Fprintf(stderr, "Error configuring container engine: %v\n", err)
		return 1
	}
	updateLock, err := reserveNoActiveUpdate(paths.root)
	if err != nil {
		fmt.Fprintf(stderr, "Error: decommission refused: %v\n", err)
		return 1
	}
	defer updateLock.Close()
	confirmation := "decommission " + config.DataDir
	fmt.Fprintln(stdout, "This disables the worker service and stops/removes only containers from this worker's recorded Compose projects. Site files, databases, configuration and credentials are preserved.")
	if !confirm(input, stdout, "Type '"+confirmation+"' to continue: ", confirmation) {
		fmt.Fprintln(stderr, "Decommission cancelled.")
		return 1
	}
	if err := serviceDisable(ctx, paths, execService); err != nil {
		fmt.Fprintf(stderr, "Error stopping/disabling worker service: %v\n", err)
		return 1
	}
	maintenanceLock, err := sites.AcquireWorkerDataLock(config.DataDir)
	if err != nil {
		fmt.Fprintf(stderr, "Error reserving worker data during decommission: %v\n", err)
		return 1
	}
	running, err := sites.InspectRunningManagedSitesLocked(ctx, config.DataDir, installedTemplatesDir(paths.root), config.Engine, maintenanceLock)
	if err != nil {
		_ = maintenanceLock.Close()
		fmt.Fprintf(stderr, "Error checking managed sites: %v\n", err)
		return 1
	}
	if len(running) == 0 {
		fmt.Fprintln(stdout, "No running managed site containers were found.")
	}
	for _, slug := range running {
		fmt.Fprintf(stdout, "Managed site %s has running containers.\n", slug)
	}
	manager, err := sites.NewManagerWithWorkerDataLock(ctx, config.DataDir, installedTemplatesDir(paths.root), config.Engine, maintenanceLock)
	if err != nil {
		_ = maintenanceLock.Close()
		fmt.Fprintf(stderr, "Error opening managed site records: %v\n", err)
		return 1
	}
	managed, err := manager.List()
	if err == nil {
		for _, site := range managed {
			if _, err := manager.Decommission(site.Slug); err != nil {
				fmt.Fprintf(stderr, "Error decommissioning managed site %s: %v\n", site.Slug, err)
				if closeErr := manager.Close(); closeErr != nil {
					fmt.Fprintf(stderr, "Error closing site manager: %v\n", closeErr)
				}
				return 1
			}
			fmt.Fprintf(stdout, "Stopped managed site %s; its data was preserved.\n", site.Slug)
		}
	}
	closeErr := manager.Close()
	if err != nil || closeErr != nil {
		fmt.Fprintf(stderr, "Error decommissioning sites: %v\n", errors.Join(err, closeErr))
		return 1
	}
	fmt.Fprintln(stdout, "Decommission complete. Site data remains in "+config.DataDir)
	return 0
}

func runUninstall(ctx context.Context, args []string, input io.Reader, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintf(stderr, "Error: unexpected uninstall argument %q\n", args[0])
		return 2
	}
	if err := requireRoot("uninstall"); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	paths, config, err := loadInstallation()
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	if err := configureServiceEnvironment(config); err != nil {
		fmt.Fprintf(stderr, "Error configuring container engine: %v\n", err)
		return 1
	}
	updateLock, err := reserveNoActiveUpdate(paths.root)
	if err != nil {
		fmt.Fprintf(stderr, "Error: uninstall refused: %v\n", err)
		return 1
	}
	defer updateLock.Close()
	confirmation := "uninstall " + paths.root
	fmt.Fprintf(stdout, "Uninstall removes the worker executable, private credentials and service definition. Site data at %s is preserved.\n", config.DataDir)
	if !confirm(input, stdout, "Type '"+confirmation+"' to continue: ", confirmation) {
		fmt.Fprintln(stderr, "Uninstall cancelled.")
		return 1
	}
	expected, err := renderService(paths, config)
	if err != nil {
		fmt.Fprintf(stderr, "Error verifying service definition: %v\n", err)
		return 1
	}
	expectedUpdateService, err := renderUpdateService(paths, config)
	if err != nil {
		fmt.Fprintf(stderr, "Error verifying update recovery service: %v\n", err)
		return 1
	}
	var expectedNetworkService, expectedNetworkTimer, expectedDockerDropIn string
	if paths.serviceOS == "linux" {
		expectedNetworkService, err = renderNetworkGuardService(paths, config)
		if err == nil {
			expectedNetworkTimer, err = renderNetworkGuardTimer()
		}
		if err == nil {
			expectedDockerDropIn, err = renderDockerNetworkGuardDropIn(paths, config)
		}
		if err != nil {
			fmt.Fprintf(stderr, "Error verifying network policy services: %v\n", err)
			return 1
		}
	}
	updateServiceInfo, err := os.Lstat(paths.updateService)
	if err != nil || !updateServiceInfo.Mode().IsRegular() || updateServiceInfo.Mode()&os.ModeSymlink != 0 {
		fmt.Fprintf(stderr, "Error: update recovery service %s is missing or not a regular file; refusing to remove it.\n", paths.updateService)
		return 1
	}
	updateCurrent, err := os.ReadFile(paths.updateService)
	if err != nil || string(updateCurrent) != expectedUpdateService {
		fmt.Fprintf(stderr, "Error: update recovery service %s is missing or changed; refusing to remove it.\n", paths.updateService)
		return 1
	}
	serviceInfo, err := os.Lstat(paths.service)
	if err != nil || !serviceInfo.Mode().IsRegular() || serviceInfo.Mode()&os.ModeSymlink != 0 {
		fmt.Fprintf(stderr, "Error: service definition %s is missing or not a regular file; refusing to remove it.\n", paths.service)
		return 1
	}
	current, err := os.ReadFile(paths.service)
	if err != nil || string(current) != expected {
		fmt.Fprintf(stderr, "Error: service definition %s is missing or changed; refusing to remove it.\n", paths.service)
		return 1
	}
	if paths.serviceOS == "linux" {
		for _, expectedFile := range []struct {
			path    string
			content string
		}{
			{paths.networkService, expectedNetworkService},
			{paths.networkTimer, expectedNetworkTimer},
			{paths.dockerDropIn, expectedDockerDropIn},
		} {
			info, err := os.Lstat(expectedFile.path)
			data, readErr := os.ReadFile(expectedFile.path)
			if err != nil || readErr != nil || !info.Mode().IsRegular() ||
				info.Mode()&os.ModeSymlink != 0 || string(data) != expectedFile.content {
				fmt.Fprintf(stderr, "Error: network isolation service file %s is missing or changed; refusing to remove it.\n", expectedFile.path)
				return 1
			}
		}
	}
	commandLink := false
	commandInfo, commandErr := os.Lstat(paths.binLink)
	if commandErr == nil {
		if commandInfo.Mode()&os.ModeSymlink == 0 {
			fmt.Fprintf(stderr, "Error: command path %s is no longer Aeris-owned; refusing to remove it.\n", paths.binLink)
			return 1
		}
		target, err := os.Readlink(paths.binLink)
		if err != nil || target != filepath.Join(paths.root, "aeris") {
			fmt.Fprintf(stderr, "Error: command link %s changed; refusing to remove it.\n", paths.binLink)
			return 1
		}
		commandLink = true
	} else if !errors.Is(commandErr, os.ErrNotExist) {
		fmt.Fprintf(stderr, "Error inspecting command link: %v\n", commandErr)
		return 1
	}
	if err := serviceDisable(ctx, paths, execService); err != nil {
		fmt.Fprintf(stderr, "Error stopping/disabling worker service: %v\n", err)
		return 1
	}
	maintenanceLock, err := sites.AcquireWorkerDataLock(config.DataDir)
	if err != nil {
		fmt.Fprintf(stderr, "Error reserving worker data during uninstall: %v\n", err)
		return 1
	}
	defer maintenanceLock.Close()
	running, err := sites.InspectRunningManagedSitesLocked(ctx, config.DataDir, installedTemplatesDir(paths.root), config.Engine, maintenanceLock)
	if err != nil {
		fmt.Fprintf(stderr, "Error checking managed sites: %v\n", err)
		return 1
	}
	if len(running) != 0 {
		fmt.Fprintf(stderr, "Error: uninstall refused; managed site containers are running: %s. Run `%s decommission` first; the worker service is disabled.\n", strings.Join(running, ", "), filepath.Join(paths.root, "aeris"))
		return 1
	}
	if paths.serviceOS == "linux" {
		bridges, err := networkguard.ManagedBridges(config.DataDir)
		if err != nil {
			fmt.Fprintf(stderr, "Error checking environment network reservations: %v\n", err)
			return 1
		}
		hostBridges, err := networkguard.HostBridges(ctx)
		if err != nil {
			fmt.Fprintf(stderr, "Error checking host network interfaces: %v\n", err)
			return 1
		}
		if len(bridges) != 0 || len(hostBridges) != 0 {
			fmt.Fprintln(stderr, "Error: purge all environments and remove Aeris bridges before uninstalling the worker; network isolation is retained.")
			return 1
		}
		if err := runServiceCommand(ctx, paths, execService, "systemctl", "disable", "--now", "aeris-networkguard.timer"); err != nil {
			fmt.Fprintf(stderr, "Error stopping network policy reconciliation: %v\n", err)
			return 1
		}
		if err := runServiceCommand(ctx, paths, execService, "systemctl", "stop", "aeris-networkguard.service"); err != nil {
			fmt.Fprintf(stderr, "Error stopping network policy service: %v\n", err)
			return 1
		}
		if err := networkguard.Remove(ctx); err != nil {
			fmt.Fprintf(stderr, "Error removing the empty-worker network policy: %v\n", err)
			return 1
		}
	}
	if err := os.Remove(paths.service); err != nil {
		fmt.Fprintf(stderr, "Error removing service definition: %v\n", err)
		return 1
	}
	if err := os.Remove(paths.updateService); err != nil {
		fmt.Fprintf(stderr, "Error removing update recovery service definition: %v\n", err)
		return 1
	}
	if paths.serviceOS == "linux" {
		for _, path := range []string{paths.networkTimer, paths.networkService, paths.dockerDropIn} {
			if err := os.Remove(path); err != nil {
				fmt.Fprintf(stderr, "Error removing network isolation service file %s: %v\n", path, err)
				return 1
			}
		}
		_ = os.Remove(filepath.Dir(paths.dockerDropIn))
	}
	if commandLink {
		if err := os.Remove(paths.binLink); err != nil {
			fmt.Fprintf(stderr, "Error removing command link: %v\n", err)
			return 1
		}
	}
	if paths.serviceOS == "linux" {
		if err := runServiceCommand(ctx, paths, execService, "systemctl", "daemon-reload"); err != nil {
			fmt.Fprintf(stderr, "Error reloading systemd units: %v\n", err)
			return 1
		}
	}
	if err := os.RemoveAll(paths.root); err != nil {
		fmt.Fprintf(stderr, "Error removing installation directory: %v\n", err)
		return 1
	}
	if err := os.RemoveAll(paths.credentials); err != nil {
		fmt.Fprintf(stderr, "Error removing credential directory: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Aeris was uninstalled. Site data remains in %s.\n", config.DataDir)
	return 0
}

func setEnvironment(environment []string, name, value string) []string {
	prefix := name + "="
	filtered := make([]string, 0, len(environment)+1)
	for _, item := range environment {
		if !strings.HasPrefix(item, prefix) {
			filtered = append(filtered, item)
		}
	}
	return append(filtered, prefix+value)
}
