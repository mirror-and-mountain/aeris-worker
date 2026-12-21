package sites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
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
			IPRange string `json:"IPRange"`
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
	insert := 1
findCommand:
	for insert < len(args) {
		switch args[insert] {
		case "-p", "--project-name", "-f", "--file", "--profile", "--project-directory", "--env-file":
			insert += 2
		default:
			break findCommand
		}
	}
	if insert >= len(args) {
		return nil, nil, errors.New("managed DNS could not locate the Compose subcommand")
	}
	allowUnsafe := args[insert] == "ps" || args[insert] == "stop" || args[insert] == "down" || args[insert] == "rm"
	address, err := ensureDNSNetwork(ctx, engine, project, networkName, bridge, allowUnsafe, values["AERIS_NETWORKGUARD_UPLINKS"])
	if err != nil {
		return nil, nil, err
	}
	resolver, err := writeDNSResolver(values["SITE_FILES_PATH"], address)
	if err != nil {
		return nil, nil, err
	}
	environment = setEnvironmentValue(environment, "AERIS_DNS_PROXY_IP", address.String())
	environment = setEnvironmentValue(environment, "AERIS_DNS_RESOLV_CONF", resolver)
	prefix := append([]string{}, args[:insert]...)
	for _, overlay := range overlays {
		prefix = append(prefix, "-f", overlay)
	}
	return append(prefix, args[insert:]...), environment, nil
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

func ensureDNSNetwork(ctx context.Context, engine, project, name, bridge string, allowUnsafe bool, uplinks string) (netip.Addr, error) {
	list := exec.CommandContext(ctx, engine, "network", "ls", "--filter", "name=^"+name+"$", "--format", "{{.Name}}")
	output, err := list.Output()
	if err != nil {
		return netip.Addr{}, fmt.Errorf("inspect managed DNS network list: %w", err)
	}
	if strings.TrimSpace(string(output)) == "" {
		mtu, err := configuredNetworkMTU(uplinks)
		if err != nil {
			return netip.Addr{}, fmt.Errorf("determine managed network MTU: %w", err)
		}
		version, err := exec.CommandContext(ctx, engine, "compose", "version", "--short").Output()
		if err != nil {
			return netip.Addr{}, fmt.Errorf("inspect Docker Compose version: %w", err)
		}
		createArgs := []string{"network", "create",
			"--driver", "bridge",
			"--label", "com.docker.compose.project=" + project,
			"--label", "com.docker.compose.network=default",
			"--label", "com.docker.compose.version=" + strings.TrimSpace(string(version)),
			"--opt", "com.docker.network.bridge.name=" + bridge,
		}
		if mtu > 0 {
			createArgs = append(createArgs, "--opt", fmt.Sprintf("com.docker.network.driver.mtu=%d", mtu))
		}
		create := exec.CommandContext(ctx, engine, append(append([]string{}, createArgs...), name)...)
		created, err := create.CombinedOutput()
		if err != nil {
			return netip.Addr{}, fmt.Errorf("create provisional managed DNS network: %w: %s", err, strings.TrimSpace(string(created)))
		}
		id := strings.TrimSpace(string(created))
		network, inspectErr := inspectDNSNetwork(ctx, engine, id)
		var subnet, gateway, pool string
		if inspectErr == nil {
			for _, config := range network.IPAM.Config {
				_, dynamicRange, err := dnsAddressRange(config.Subnet, config.Gateway)
				if err == nil {
					subnet, gateway, pool = config.Subnet, config.Gateway, dynamicRange.String()
					break
				}
			}
			if pool == "" {
				inspectErr = errors.New("provisional managed DNS network has no usable IPv4 subnet")
			}
		}
		remove := exec.CommandContext(ctx, engine, "network", "rm", id)
		if output, err := remove.CombinedOutput(); err != nil {
			return netip.Addr{}, errors.Join(inspectErr, fmt.Errorf("remove provisional managed DNS network: %w: %s", err, strings.TrimSpace(string(output))))
		}
		if inspectErr != nil {
			return netip.Addr{}, inspectErr
		}
		createArgs = append(createArgs, "--subnet", subnet, "--gateway", gateway, "--ip-range", pool, name)
		if output, err := exec.CommandContext(ctx, engine, createArgs...).CombinedOutput(); err != nil {
			return netip.Addr{}, fmt.Errorf("create managed DNS network: %w: %s", err, strings.TrimSpace(string(output)))
		}
	} else if strings.TrimSpace(string(output)) != name {
		return netip.Addr{}, fmt.Errorf("managed DNS network lookup returned an unexpected name: %q", strings.TrimSpace(string(output)))
	}
	network, err := inspectDNSNetwork(ctx, engine, name)
	if err != nil {
		return netip.Addr{}, err
	}
	if network.Driver != "bridge" || network.Options["com.docker.network.bridge.name"] != bridge ||
		network.Labels["com.docker.compose.project"] != project || network.Labels["com.docker.compose.network"] != "default" {
		return netip.Addr{}, errors.New("managed DNS network does not match its reserved project and bridge")
	}
	for _, config := range network.IPAM.Config {
		address, err := dnsProxyAddress(config.Subnet, config.Gateway)
		if err != nil {
			continue
		}
		if !allowUnsafe {
			_, expectedRange, rangeErr := dnsAddressRange(config.Subnet, config.Gateway)
			dynamicRange, parseErr := netip.ParsePrefix(config.IPRange)
			if rangeErr != nil || parseErr != nil || dynamicRange.Masked() != expectedRange {
				return netip.Addr{}, errors.New("managed DNS network does not reserve the proxy address; remove and recreate the environment containers without deleting its data")
			}
		}
		for _, container := range network.Containers {
			assigned, err := netip.ParsePrefix(container.IPv4Address)
			if !allowUnsafe && err == nil && assigned.Addr() == address && strings.TrimPrefix(container.Name, "/") != project+"-dns-proxy-1" {
				return netip.Addr{}, errors.New("reserved managed DNS address is already assigned to another container")
			}
		}
		return address, nil
	}
	return netip.Addr{}, errors.New("managed DNS network has no usable IPv4 gateway")
}

func configuredNetworkMTU(uplinks string) (int, error) {
	if strings.TrimSpace(uplinks) == "" {
		return 0, nil
	}
	mtus := make([]int, 0)
	for _, name := range strings.Split(uplinks, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			return 0, errors.New("configured uplinks contain an empty interface name")
		}
		iface, err := net.InterfaceByName(name)
		if err != nil {
			return 0, fmt.Errorf("inspect uplink %q: %w", name, err)
		}
		mtus = append(mtus, iface.MTU)
	}

	return minimumMTU(mtus)
}

func minimumMTU(mtus []int) (int, error) {
	if len(mtus) == 0 {
		return 0, errors.New("no uplink MTUs are configured")
	}
	minimum := mtus[0]
	if minimum < 576 || minimum > 65535 {
		return 0, errors.New("uplink MTU is outside the supported IPv4 range")
	}
	for _, mtu := range mtus[1:] {
		if mtu < 576 || mtu > 65535 {
			return 0, errors.New("uplink MTU is outside the supported IPv4 range")
		}
		if mtu < minimum {
			minimum = mtu
		}
	}

	return minimum, nil
}

func inspectDNSNetwork(ctx context.Context, engine, name string) (dockerNetwork, error) {
	output, err := exec.CommandContext(ctx, engine, "network", "inspect", name).Output()
	if err != nil {
		return dockerNetwork{}, fmt.Errorf("inspect managed DNS network: %w", err)
	}
	var networks []dockerNetwork
	if err := json.Unmarshal(output, &networks); err != nil || len(networks) != 1 {
		return dockerNetwork{}, errors.New("decode managed DNS network inspection")
	}
	return networks[0], nil
}

func dnsProxyAddress(subnetValue, gatewayValue string) (netip.Addr, error) {
	subnet, err := netip.ParsePrefix(subnetValue)
	if err != nil || !subnet.Addr().Is4() {
		return netip.Addr{}, errors.New("managed DNS requires an IPv4 subnet")
	}
	gateway, err := netip.ParseAddr(gatewayValue)
	if err != nil || !gateway.Is4() || !subnet.Contains(gateway) {
		return netip.Addr{}, errors.New("managed DNS network has an invalid gateway")
	}
	address := gateway.Next()
	if !address.IsValid() || !subnet.Contains(address) {
		return netip.Addr{}, errors.New("managed DNS network has no usable proxy address")
	}
	return address, nil
}

func dnsAddressRange(subnetValue, gatewayValue string) (netip.Addr, netip.Prefix, error) {
	address, err := dnsProxyAddress(subnetValue, gatewayValue)
	if err != nil {
		return netip.Addr{}, netip.Prefix{}, err
	}
	subnet, _ := netip.ParsePrefix(subnetValue)
	if subnet.Bits() > 27 {
		return netip.Addr{}, netip.Prefix{}, errors.New("managed DNS requires an IPv4 subnet with room for its services")
	}
	subnet = subnet.Masked()
	gateway, _ := netip.ParseAddr(gatewayValue)
	bytes := subnet.Addr().As4()
	bytes[subnet.Bits()/8] |= 1 << (7 - uint(subnet.Bits()%8))
	dynamicRange := netip.PrefixFrom(netip.AddrFrom4(bytes), subnet.Bits()+1)
	if !address.IsValid() || !subnet.Contains(address) || dynamicRange.Contains(address) || dynamicRange.Contains(gateway) {
		return netip.Addr{}, netip.Prefix{}, errors.New("managed DNS proxy address is not outside the dynamic address range")
	}
	return address, dynamicRange, nil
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
