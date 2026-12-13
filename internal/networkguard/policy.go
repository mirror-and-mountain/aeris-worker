// Package networkguard manages the worker's host firewall policy.
package networkguard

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
	"regexp"
	"sort"
	"strings"
)

var bridgePattern = regexp.MustCompile(`^aeris[0-9a-f]{10}$`)
var interfacePattern = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,15}$`)
var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,40}$`)
var suffixPattern = regexp.MustCompile(`^[0-9a-f]{12}$`)

// Config describes the interfaces and additional routed networks to protect.
type Config struct {
	Bridges          []string       `json:"-"`
	Uplinks          []string       `json:"uplinks"`
	ProtectedSubnets []netip.Prefix `json:"protected_subnets,omitempty"`
}

// BridgeForProject derives a stable, Linux-compatible bridge name from a
// worker-managed Compose project identifier.
func BridgeForProject(project string) (string, error) {
	if len(project) < 13 || project[len(project)-13] != '-' {
		return "", errors.New("invalid managed project identifier")
	}
	suffix := project[len(project)-12:]
	if !suffixPattern.MatchString(suffix) {
		return "", errors.New("invalid managed project identifier")
	}
	return "aeris" + suffix[:10], nil
}

// ManagedBridges reads the bridge reservations from the worker's site records.
func ManagedBridges(dataDir string) ([]string, error) {
	info, err := os.Lstat(dataDir)
	if err != nil {
		return nil, fmt.Errorf("inspect worker data directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("worker data directory must be a private real directory")
	}
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return nil, fmt.Errorf("list worker data directory: %w", err)
	}
	bridges := make([]string, 0)
	seen := make(map[string]string)
	for _, entry := range entries {
		if !entry.IsDir() || !slugPattern.MatchString(entry.Name()) {
			continue
		}
		dir := filepath.Join(dataDir, entry.Name())
		dirInfo, err := os.Lstat(dir)
		if err != nil || !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 || dirInfo.Mode().Perm()&0077 != 0 {
			return nil, fmt.Errorf("unsafe site data directory %s", entry.Name())
		}
		path := filepath.Join(dir, "site.json")
		fileInfo, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !fileInfo.Mode().IsRegular() || fileInfo.Mode()&os.ModeSymlink != 0 ||
			fileInfo.Mode().Perm()&0077 != 0 || fileInfo.Size() > 1<<20 {
			return nil, fmt.Errorf("unsafe site record for %s", entry.Name())
		}
		file, err := os.Open(path)
		if err != nil {
			return nil, fmt.Errorf("open site record for %s: %w", entry.Name(), err)
		}
		var record struct {
			Slug          string `json:"slug"`
			Project       string `json:"project"`
			NetworkBridge string `json:"network_bridge"`
		}
		decoder := json.NewDecoder(io.LimitReader(file, 1<<20))
		decodeErr := decoder.Decode(&record)
		if decodeErr == nil {
			var trailing any
			if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
				if err == nil {
					decodeErr = errors.New("multiple JSON values in site record")
				} else {
					decodeErr = err
				}
			}
		}
		closeErr := file.Close()
		if err := errors.Join(decodeErr, closeErr); err != nil {
			return nil, fmt.Errorf("decode site record for %s: %w", entry.Name(), err)
		}
		expected, err := BridgeForProject(record.Project)
		if err != nil || record.Slug != entry.Name() || !strings.HasPrefix(record.Project, "aeris-"+entry.Name()+"-") ||
			record.NetworkBridge != expected {
			return nil, fmt.Errorf("site %s has a missing or invalid network bridge reservation", entry.Name())
		}
		if previous, ok := seen[record.NetworkBridge]; ok {
			return nil, fmt.Errorf("site network bridge collision between %s and %s", previous, record.Slug)
		}
		seen[record.NetworkBridge] = record.Slug
		bridges = append(bridges, record.NetworkBridge)
	}
	return bridges, nil
}

// Apply atomically installs the generated host policy using nftables.
func Apply(ctx context.Context, config Config) error {
	script, err := transaction(config, false)
	if err != nil {
		return err
	}
	tableExists, err := tableExists(ctx, "aeris_isolation")
	if err != nil {
		return err
	}
	if tableExists {
		script, err = transaction(config, true)
		if err != nil {
			return err
		}
	}
	command := exec.CommandContext(ctx, "nft", "-f", "-")
	command.Stdin = strings.NewReader(script)
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("apply nftables isolation policy: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func tableExists(ctx context.Context, table string) (bool, error) {
	command := exec.CommandContext(ctx, "nft", "list", "tables")
	output, err := command.Output()
	if err != nil {
		return false, fmt.Errorf("inspect nftables tables: %w", err)
	}
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "table" && fields[1] == "inet" && fields[2] == table {
			return true, nil
		}
	}
	return false, nil
}

// HostBridges reports Linux interfaces in Aeris's reserved bridge namespace.
func HostBridges(ctx context.Context) ([]string, error) {
	command := exec.CommandContext(ctx, "ip", "-j", "link", "show")
	output, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("inspect host network interfaces: %w", err)
	}
	var links []struct {
		Name string `json:"ifname"`
	}
	if err := json.Unmarshal(output, &links); err != nil {
		return nil, fmt.Errorf("decode host network interfaces: %w", err)
	}
	bridges := make([]string, 0)
	for _, link := range links {
		if strings.HasPrefix(link.Name, "aeris") {
			bridges = append(bridges, link.Name)
		}
	}
	sort.Strings(bridges)
	return bridges, nil
}

// Remove deletes Aeris's dedicated nftables table when present.
func Remove(ctx context.Context) error {
	list := exec.CommandContext(ctx, "nft", "list", "tables")
	output, err := list.Output()
	if err != nil {
		return fmt.Errorf("inspect nftables tables: %w", err)
	}
	if !strings.Contains(string(output), "table inet aeris_isolation") {
		return nil
	}
	command := exec.CommandContext(ctx, "nft", "delete", "table", "inet", "aeris_isolation")
	output, err = command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("remove nftables isolation policy: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

var ipv4Special = []string{
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
	"168.63.129.16/32", "169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24",
	"192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15",
	"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
}

// Transaction returns one atomic nftables replacement for the Aeris table.
// Operators must include all non-public routed networks in ProtectedSubnets;
// this function cannot discover private networks behind a default route.
func Transaction(config Config) (string, error) {
	return transaction(config, true)
}

func transaction(config Config, replace bool) (string, error) {
	if len(config.Uplinks) == 0 {
		return "", errors.New("at least one external uplink is required")
	}
	bridges, err := names(config.Bridges, bridgePattern)
	if err != nil {
		return "", fmt.Errorf("invalid managed bridge: %w", err)
	}
	uplinks, err := names(config.Uplinks, interfacePattern)
	if err != nil {
		return "", fmt.Errorf("invalid uplink: %w", err)
	}
	for _, name := range uplinks {
		if strings.HasPrefix(name, "aeris") {
			return "", errors.New("managed bridge namespace cannot be an uplink")
		}
	}
	v4 := append([]string(nil), ipv4Special...)
	v6 := []string{"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20"}
	for _, prefix := range config.ProtectedSubnets {
		if !prefix.IsValid() || prefix != prefix.Masked() || prefix.Addr().Is4In6() {
			return "", errors.New("protected subnet must be a canonical IPv4 or IPv6 prefix")
		}
		if prefix.Addr().Is4() {
			v4 = append(v4, prefix.String())
		} else {
			v6 = append(v6, prefix.String())
		}
	}
	sort.Strings(v4)
	sort.Strings(v6)
	var script strings.Builder
	if replace {
		script.WriteString("delete table inet aeris_isolation\n")
	}
	script.WriteString("add table inet aeris_isolation\n")
	script.WriteString("add chain inet aeris_isolation prerouting { type filter hook prerouting priority -150; policy accept; }\n")
	script.WriteString("add chain inet aeris_isolation input { type filter hook input priority -10; policy accept; }\n")
	script.WriteString("add chain inet aeris_isolation forward { type filter hook forward priority -10; policy accept; }\n")
	var unregistered string
	if len(bridges) > 0 {
		quoted := make([]string, len(bridges))
		for i, bridge := range bridges {
			quoted[i] = fmt.Sprintf("%q", bridge)
		}
		unregistered = " iifname != { " + strings.Join(quoted, ", ") + " }"
	}
	for _, chain := range []string{"prerouting", "input", "forward"} {
		fmt.Fprintf(&script, "add rule inet aeris_isolation %s iifname \"aeris*\"%s drop\n", chain, unregistered)
	}
	for _, chain := range []string{"prerouting", "input"} {
		fmt.Fprintf(&script, "add rule inet aeris_isolation %s iifname \"aeris*\" ip6 hoplimit 255 icmpv6 type { nd-neighbor-solicit, nd-neighbor-advert } accept\n", chain)
	}
	script.WriteString(`add rule inet aeris_isolation prerouting iifname "aeris*" ct direction reply accept` + "\n")
	script.WriteString(`add rule inet aeris_isolation prerouting iifname "aeris*" fib daddr type local drop` + "\n")
	script.WriteString(`add rule inet aeris_isolation input iifname "aeris*" ct direction reply accept` + "\n")
	script.WriteString(`add rule inet aeris_isolation input iifname "aeris*" drop` + "\n")
	if len(bridges) > 0 {
		pairs := make([]string, len(bridges))
		for i, bridge := range bridges {
			pairs[i] = fmt.Sprintf("%q . %q", bridge, bridge)
		}
		fmt.Fprintf(&script, "add rule inet aeris_isolation forward iifname . oifname { %s } accept\n", strings.Join(pairs, ", "))
	}
	script.WriteString(`add rule inet aeris_isolation forward iifname "aeris*" ct direction reply accept` + "\n")
	fmt.Fprintf(&script, "add rule inet aeris_isolation forward iifname \"aeris*\" ip daddr { %s } drop\n", strings.Join(v4, ", "))
	script.WriteString(`add rule inet aeris_isolation forward iifname "aeris*" ip6 daddr != 2000::/3 drop` + "\n")
	fmt.Fprintf(&script, "add rule inet aeris_isolation forward iifname \"aeris*\" ip6 daddr { %s } drop\n", strings.Join(v6, ", "))
	quoted := make([]string, len(uplinks))
	for i, uplink := range uplinks {
		quoted[i] = fmt.Sprintf("%q", uplink)
	}
	fmt.Fprintf(&script, "add rule inet aeris_isolation forward iifname \"aeris*\" oifname != { %s } drop\n", strings.Join(quoted, ", "))
	return script.String(), nil
}

func names(input []string, pattern *regexp.Regexp) ([]string, error) {
	result := append([]string(nil), input...)
	sort.Strings(result)
	for i, value := range result {
		if !pattern.MatchString(value) || (i > 0 && value == result[i-1]) {
			return nil, fmt.Errorf("%q", value)
		}
	}
	return result, nil
}
