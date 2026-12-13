package networkguard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var sshTablePattern = regexp.MustCompile(`^aeris_ssh_[0-9a-f]{12}$`)

// SSHIngress controls only an operator-reserved host TCP port range before
// Docker's destination NAT. Other host services and firewall tables are untouched.
type SSHIngress struct {
	Table        string
	BindAddress  netip.Addr
	PortStart    int
	PortEnd      int
	AllowedPorts []int
}

// SSHTransaction replaces this worker's ingress table atomically.
func SSHTransaction(config SSHIngress, replace bool) (string, error) {
	if !sshTablePattern.MatchString(config.Table) || !config.BindAddress.IsValid() ||
		config.BindAddress.Is4In6() || config.PortStart < 1024 || config.PortEnd > 65535 ||
		config.PortStart > config.PortEnd {
		return "", errors.New("invalid worker SSH ingress configuration")
	}
	ports := append([]int(nil), config.AllowedPorts...)
	sort.Ints(ports)
	values := make([]string, 0, len(ports))
	for i, port := range ports {
		if port < config.PortStart || port > config.PortEnd || i > 0 && port == ports[i-1] {
			return "", errors.New("SSH allow-list contains an invalid or duplicate port")
		}
		values = append(values, strconv.Itoa(port))
	}
	var script strings.Builder
	if replace {
		fmt.Fprintf(&script, "delete table inet %s\n", config.Table)
	}
	fmt.Fprintf(&script, "add table inet %s\n", config.Table)
	fmt.Fprintf(&script, "add set inet %s allowed_ports { type inet_service; }\n", config.Table)
	if len(values) != 0 {
		fmt.Fprintf(&script, "add element inet %s allowed_ports { %s }\n", config.Table, strings.Join(values, ", "))
	}
	fmt.Fprintf(&script, "add chain inet %s ingress { type filter hook prerouting priority -110; policy accept; }\n", config.Table)
	family := "ip"
	if config.BindAddress.Is6() {
		family = "ip6"
	}
	destination := fmt.Sprintf("%s daddr %s", family, config.BindAddress)
	if config.BindAddress.IsUnspecified() {
		protocol := "ipv4"
		if config.BindAddress.Is6() {
			protocol = "ipv6"
		}
		destination = "meta nfproto " + protocol
	}
	// Local worker probes bypass ingress; forwarded traffic for other hosts does not match.
	match := fmt.Sprintf("iifname != \"lo\" fib daddr type local %s meta l4proto tcp", destination)
	// Outbound connections can use reserved ports as ephemeral source ports.
	fmt.Fprintf(&script, "add rule inet %s ingress %s tcp dport %d-%d ct direction reply return\n",
		config.Table, match, config.PortStart, config.PortEnd)
	fmt.Fprintf(&script, "add rule inet %s ingress %s tcp dport %d-%d tcp dport != @allowed_ports drop comment \"aeris-ssh|%s|%d|%d\"\n",
		config.Table, match, config.PortStart, config.PortEnd, config.BindAddress, config.PortStart, config.PortEnd)
	return script.String(), nil
}

// ApplySSHIngress installs an atomic, fail-closed allow-list.
func ApplySSHIngress(ctx context.Context, config SSHIngress) error {
	if _, err := SSHTransaction(config, false); err != nil {
		return err
	}
	if err := validateSSHTableOwnership(ctx, config); err != nil {
		return err
	}
	exists, err := tableExists(ctx, config.Table)
	if err != nil {
		return err
	}
	script, err := SSHTransaction(config, exists)
	if err != nil {
		return err
	}
	command := exec.CommandContext(ctx, "nft", "-f", "-")
	command.Stdin = strings.NewReader(script)
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("apply worker SSH firewall: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func validateSSHTableOwnership(ctx context.Context, config SSHIngress) error {
	output, err := exec.CommandContext(ctx, "nft", "-j", "list", "tables").Output()
	if err != nil {
		return fmt.Errorf("inspect worker SSH firewall ownership: %w", err)
	}
	var tables struct {
		Entries []struct {
			Table struct {
				Family string `json:"family"`
				Name   string `json:"name"`
			} `json:"table"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal(output, &tables); err != nil {
		return err
	}
	for _, entry := range tables.Entries {
		table := entry.Table
		if table.Family != "inet" || table.Name == config.Table || !sshTablePattern.MatchString(table.Name) {
			continue
		}
		output, err := exec.CommandContext(ctx, "nft", "-j", "list", "table", "inet", table.Name).Output()
		if err != nil {
			return fmt.Errorf("inspect other worker SSH range: %w", err)
		}
		var details struct {
			Entries []struct {
				Rule struct {
					Comment string `json:"comment"`
				} `json:"rule"`
			} `json:"nftables"`
		}
		if err := json.Unmarshal(output, &details); err != nil {
			return err
		}
		comment := ""
		for _, detail := range details.Entries {
			if strings.HasPrefix(detail.Rule.Comment, "aeris-ssh|") {
				comment = detail.Rule.Comment
			}
		}
		fields := strings.Split(comment, "|")
		if len(fields) != 4 || fields[0] != "aeris-ssh" {
			return errors.New("another worker SSH firewall has unrecognized ownership metadata")
		}
		bind, bindErr := netip.ParseAddr(fields[1])
		start, startErr := strconv.Atoi(fields[2])
		end, endErr := strconv.Atoi(fields[3])
		other := SSHIngress{Table: table.Name, BindAddress: bind, PortStart: start, PortEnd: end}
		_, validationErr := SSHTransaction(other, false)
		if err := errors.Join(bindErr, startErr, endErr, validationErr); err != nil {
			return fmt.Errorf("invalid other worker SSH ownership metadata: %w", err)
		}
		if sshRangesOverlap(config, other) {
			return errors.New("native SSH port range overlaps another worker's managed ingress; choose an exclusive range or bind address")
		}
	}
	return nil
}

func sshRangesOverlap(a, b SSHIngress) bool {
	return a.BindAddress.Is4() == b.BindAddress.Is4() && a.PortStart <= b.PortEnd && b.PortStart <= a.PortEnd &&
		(a.BindAddress.IsUnspecified() || b.BindAddress.IsUnspecified() || a.BindAddress == b.BindAddress)
}

// RemoveSSHIngress removes only this worker's dedicated table.
func RemoveSSHIngress(ctx context.Context, table string) error {
	if !sshTablePattern.MatchString(table) {
		return errors.New("invalid worker SSH firewall table")
	}
	exists, err := tableExists(ctx, table)
	if err != nil || !exists {
		return err
	}
	output, err := exec.CommandContext(ctx, "nft", "delete", "table", "inet", table).CombinedOutput()
	if err != nil {
		return fmt.Errorf("remove worker SSH firewall: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}
