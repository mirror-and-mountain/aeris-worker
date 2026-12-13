package networkguard

import (
	"net/netip"
	"strings"
	"testing"
)

func TestSSHIngressBlocksUnassignedReservedPortsBeforeDockerNAT(t *testing.T) {
	config := SSHIngress{Table: "aeris_ssh_0123456789ab", BindAddress: netip.MustParseAddr("192.0.2.10"),
		PortStart: 52000, PortEnd: 52100, AllowedPorts: []int{52002, 52001}}
	script, err := SSHTransaction(config, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{
		"delete table inet aeris_ssh_0123456789ab",
		"hook prerouting priority -110",
		"allowed_ports { 52001, 52002 }",
		"fib daddr type local ip daddr 192.0.2.10",
		"tcp dport 52000-52100 ct direction reply return",
		"tcp dport 52000-52100 tcp dport != @allowed_ports drop",
	} {
		if !strings.Contains(script, required) {
			t.Fatalf("missing %q in %s", required, script)
		}
	}
	if strings.Index(script, "ct direction reply return") > strings.Index(script, "tcp dport != @allowed_ports drop") {
		t.Fatal("outbound reply exemption follows the reserved-port denial")
	}
	if strings.Contains(script, "flush ruleset") || strings.Contains(script, "aeris_isolation") {
		t.Fatal("SSH policy changed an unrelated firewall")
	}
	config.BindAddress = netip.IPv6Unspecified()
	config.AllowedPorts = nil
	script, err = SSHTransaction(config, false)
	if err != nil || !strings.Contains(script, "meta nfproto ipv6") || strings.Contains(script, "delete table") {
		t.Fatalf("empty IPv6 policy: %s %v", script, err)
	}
}

func TestSSHIngressRejectsOutOfRangePortsAndUnsafeTables(t *testing.T) {
	config := SSHIngress{Table: "aeris_ssh_0123456789ab", BindAddress: netip.MustParseAddr("0.0.0.0"),
		PortStart: 52000, PortEnd: 52100}
	for _, ports := range [][]int{{22}, {51999}, {52101}, {52001, 52001}} {
		config.AllowedPorts = ports
		if _, err := SSHTransaction(config, true); err == nil {
			t.Fatalf("accepted invalid ports %v", ports)
		}
	}
	config.AllowedPorts = nil
	config.Table = "aeris_ssh_; flush ruleset"
	if _, err := SSHTransaction(config, true); err == nil {
		t.Fatal("accepted unsafe table name")
	}
}

func TestWorkerSSHRangesCannotOverlapOnTheSameBindAddress(t *testing.T) {
	first := SSHIngress{BindAddress: netip.MustParseAddr("0.0.0.0"), PortStart: 52000, PortEnd: 52100}
	second := SSHIngress{BindAddress: netip.MustParseAddr("192.0.2.10"), PortStart: 52100, PortEnd: 52200}
	if !sshRangesOverlap(first, second) {
		t.Fatal("overlapping wildcard bind was accepted")
	}
	first.BindAddress = netip.MustParseAddr("192.0.2.20")
	if sshRangesOverlap(first, second) {
		t.Fatal("independent bind addresses collided")
	}
	first.BindAddress = second.BindAddress
	first.PortEnd = 52099
	if sshRangesOverlap(first, second) {
		t.Fatal("adjacent reserved ranges collided")
	}
}
