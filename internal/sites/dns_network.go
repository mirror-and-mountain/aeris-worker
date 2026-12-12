package sites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/mirror-and-mountain/aeris-worker/internal/networkguard"
)

type dockerNetwork struct {
	Driver  string            `json:"Driver"`
	Options map[string]string `json:"Options"`
	Labels  map[string]string `json:"Labels"`
	IPAM    struct {
		Config []struct {
			Subnet  string `json:"Subnet"`
			Gateway string `json:"Gateway"`
		} `json:"Config"`
	} `json:"IPAM"`
	Containers map[string]struct {
		Name        string `json:"Name"`
		IPv4Address string `json:"IPv4Address"`
	} `json:"Containers"`
}

func prepareDNSCompose(ctx context.Context, engine string, args, environment []string) ([]string, []string, error) {
	values := make(map[string]string, len(environment))
	for _, entry := range environment {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			values[key] = value
		}
	}
	if values["AERIS_DNS_ENABLED"] != "true" || len(args) < 2 || args[0] != "compose" {
		return args, environment, nil
	}
	if engine != "docker" {
		return nil, nil, errors.New("managed DNS isolation requires Docker")
	}
	project, composeFile := "", ""
	var composeFiles []string
	for i := 1; i < len(args)-1; i++ {
		switch args[i] {
		case "-p", "--project-name":
			project = args[i+1]
			i++
		case "-f", "--file":
			composeFiles = append(composeFiles, args[i+1])
			if composeFile == "" {
				composeFile = args[i+1]
			}
			i++
		}
	}
	if project == "" || composeFile == "" {
		return nil, nil, errors.New("managed DNS requires an explicit Compose project and file")
	}
	expectedBridge, err := networkguard.BridgeForProject(project)
	if err != nil {
		return nil, nil, fmt.Errorf("prepare isolated DNS network: %w", err)
	}
	networkName := values["AERIS_NETWORK_NAME"]
	bridge := values["AERIS_NETWORK_BRIDGE"]
	if networkName != project+"-net" || bridge != expectedBridge {
		return nil, nil, errors.New("managed DNS network reservation does not match the Compose project")
	}
	binary := values["AERIS_WORKER_BINARY"]
	info, err := os.Lstat(binary)
	if err != nil || !filepath.IsAbs(binary) || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0111 == 0 {
		return nil, nil, errors.New("managed DNS requires an absolute, executable worker binary")
	}
	overlayNames := []string{"compose.dns.yaml"}
	seenOverlays := map[string]bool{"compose.dns.yaml": true}
	overlayByComposeFile := map[string]string{
		"compose.yaml":        "compose.dns.base.yaml",
		"compose.dev.yaml":    "compose.dns.dev.yaml",
		"compose.setup.yaml":  "compose.dns.setup.yaml",
		"compose.ssh.yaml":    "compose.dns.ssh.yaml",
		"compose.editor.yaml": "compose.dns.editor.yaml",
	}
	for _, file := range composeFiles {
		if name := overlayByComposeFile[filepath.Base(file)]; name != "" && !seenOverlays[name] {
			overlayNames = append(overlayNames, name)
			seenOverlays[name] = true
		}
	}
	overlays := make([]string, len(overlayNames))
	for i, name := range overlayNames {
		overlay := filepath.Join(filepath.Dir(composeFile), name)
		overlayInfo, err := os.Lstat(overlay)
		if err != nil {
			return nil, nil, fmt.Errorf("managed DNS Compose overlay %s is unavailable: %w", name, err)
		}
		if !overlayInfo.Mode().IsRegular() || overlayInfo.Mode()&os.ModeSymlink != 0 {
			return nil, nil, fmt.Errorf("managed DNS Compose overlay %s is not a regular file", name)
		}
		overlays[i] = overlay
	}
	address, err := ensureDNSNetwork(ctx, engine, project, networkName, bridge)
	if err != nil {
		return nil, nil, err
	}
	resolver, err := writeDNSResolver(values["SITE_FILES_PATH"], address)
	if err != nil {
		return nil, nil, err
	}
	environment = setEnvironmentValue(environment, "AERIS_DNS_PROXY_IP", address.String())
	environment = setEnvironmentValue(environment, "AERIS_DNS_RESOLV_CONF", resolver)
	insert := 1
	for insert < len(args) {
		switch args[insert] {
		case "-p", "--project-name", "-f", "--file", "--profile", "--project-directory", "--env-file":
			insert += 2
		default:
			prefix := append([]string{}, args[:insert]...)
			for _, overlay := range overlays {
				prefix = append(prefix, "-f", overlay)
			}
			return append(prefix, args[insert:]...), environment, nil
		}
	}
	return nil, nil, errors.New("managed DNS could not locate the Compose subcommand")
}

func setEnvironmentValue(environment []string, key, value string) []string {
	result := make([]string, 0, len(environment)+1)
	for _, entry := range environment {
		name, _, ok := strings.Cut(entry, "=")
		if !ok || name != key {
			result = append(result, entry)
		}
	}
	return append(result, key+"="+value)
}

func ensureDNSNetwork(ctx context.Context, engine, project, name, bridge string) (netip.Addr, error) {
	list := exec.CommandContext(ctx, engine, "network", "ls", "--filter", "name=^"+name+"$", "--format", "{{.Name}}")
	output, err := list.Output()
	if err != nil {
		return netip.Addr{}, fmt.Errorf("inspect managed DNS network list: %w", err)
	}
	if strings.TrimSpace(string(output)) == "" {
		version, err := exec.CommandContext(ctx, engine, "compose", "version", "--short").Output()
		if err != nil {
			return netip.Addr{}, fmt.Errorf("inspect Docker Compose version: %w", err)
		}
		create := exec.CommandContext(ctx, engine, "network", "create",
			"--driver", "bridge",
			"--label", "com.docker.compose.project="+project,
			"--label", "com.docker.compose.network=default",
			"--label", "com.docker.compose.version="+strings.TrimSpace(string(version)),
			"--opt", "com.docker.network.bridge.name="+bridge,
			name)
		if output, err := create.CombinedOutput(); err != nil {
			return netip.Addr{}, fmt.Errorf("create managed DNS network: %w: %s", err, strings.TrimSpace(string(output)))
		}
	} else if strings.TrimSpace(string(output)) != name {
		return netip.Addr{}, fmt.Errorf("managed DNS network lookup returned an unexpected name: %q", strings.TrimSpace(string(output)))
	}
	inspect := exec.CommandContext(ctx, engine, "network", "inspect", name)
	output, err = inspect.Output()
	if err != nil {
		return netip.Addr{}, fmt.Errorf("inspect managed DNS network: %w", err)
	}
	var networks []dockerNetwork
	if err := json.Unmarshal(output, &networks); err != nil || len(networks) != 1 {
		return netip.Addr{}, errors.New("decode managed DNS network inspection")
	}
	network := networks[0]
	if network.Driver != "bridge" || network.Options["com.docker.network.bridge.name"] != bridge ||
		network.Labels["com.docker.compose.project"] != project || network.Labels["com.docker.compose.network"] != "default" {
		return netip.Addr{}, errors.New("managed DNS network does not match its reserved project and bridge")
	}
	for _, config := range network.IPAM.Config {
		subnet, err := netip.ParsePrefix(config.Subnet)
		if err != nil || !subnet.Addr().Is4() {
			continue
		}
		gateway, err := netip.ParseAddr(config.Gateway)
		if err != nil || !gateway.Is4() || !subnet.Contains(gateway) {
			continue
		}
		address := gateway.Next()
		if !address.IsValid() || !subnet.Contains(address) {
			continue
		}
		for _, container := range network.Containers {
			assigned, err := netip.ParsePrefix(container.IPv4Address)
			if err == nil && assigned.Addr() == address && strings.TrimPrefix(container.Name, "/") != project+"-dns-proxy-1" {
				return netip.Addr{}, errors.New("reserved managed DNS address is already assigned to another container")
			}
		}
		return address, nil
	}
	return netip.Addr{}, errors.New("managed DNS network has no usable IPv4 gateway")
}

func writeDNSResolver(siteFiles string, address netip.Addr) (string, error) {
	if !filepath.IsAbs(siteFiles) || !address.Is4() {
		return "", errors.New("managed DNS requires an absolute site-files path and IPv4 proxy address")
	}
	filesInfo, err := os.Lstat(siteFiles)
	if err != nil || !filesInfo.IsDir() || filesInfo.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("managed DNS site-files path is missing or unsafe")
	}
	siteDir := filepath.Dir(siteFiles)
	dirInfo, err := os.Lstat(siteDir)
	if err != nil || !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 || dirInfo.Mode().Perm()&0077 != 0 {
		return "", errors.New("managed DNS site directory is missing or unsafe")
	}
	resolver := filepath.Join(siteDir, "dns.resolv.conf")
	if info, err := os.Lstat(resolver); err == nil && (!info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
		return "", errors.New("managed DNS resolver file is not a regular file")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("inspect managed DNS resolver file: %w", err)
	}
	file, err := os.CreateTemp(siteDir, ".dns-resolv-*")
	if err != nil {
		return "", fmt.Errorf("create managed DNS resolver file: %w", err)
	}
	defer os.Remove(file.Name())
	if err := file.Chmod(0644); err != nil {
		return "", errors.Join(err, file.Close())
	}
	_, writeErr := io.WriteString(file, "nameserver "+address.String()+"\noptions timeout:2 attempts:2\n")
	if writeErr == nil {
		writeErr = file.Sync()
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return "", fmt.Errorf("write managed DNS resolver file: %w", err)
	}
	if err := os.Rename(file.Name(), resolver); err != nil {
		return "", fmt.Errorf("publish managed DNS resolver file: %w", err)
	}
	return resolver, nil
}

func prepareManagedCompose(ctx context.Context, engine string, args, environment []string) ([]string, []string, error) {
	if err := ensureNetworkPolicy(ctx, engine, args, environment); err != nil {
		return nil, nil, err
	}
	return prepareDNSCompose(ctx, engine, args, environment)
}
