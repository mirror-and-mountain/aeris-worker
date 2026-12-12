package networkguard

import (
	"encoding/json"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBridgeForProjectUsesStableBridgeNamespace(t *testing.T) {
	bridge, err := BridgeForProject("aeris-my-site-abcdef012345")
	if err != nil {
		t.Fatal(err)
	}
	if bridge != "aerisabcdef0123" {
		t.Fatalf("bridge = %q", bridge)
	}
	for _, invalid := range []string{"aeris-my-site", "aeris-my-site-ABCDEF012345", "aeris-my-site-abcdef01234x"} {
		if _, err := BridgeForProject(invalid); err == nil {
			t.Errorf("accepted invalid project %q", invalid)
		}
	}
}

func TestManagedBridgesReadsAndValidatesSiteReservations(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	record := map[string]string{
		"slug": "one-site", "project": "aeris-one-site-abcdef012345",
		"network_bridge": "aerisabcdef0123",
	}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, record["slug"])
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "site.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	bridges, err := ManagedBridges(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(bridges) != 1 || bridges[0] != record["network_bridge"] {
		t.Fatalf("managed bridges = %#v", bridges)
	}

	record["network_bridge"] = "br-unsafe"
	data, err = json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "site.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ManagedBridges(root); err == nil {
		t.Fatal("accepted a site record with an invalid bridge reservation")
	}
}

func TestTransactionRejectsInvalidConfiguration(t *testing.T) {
	tests := []Config{
		{},
		{Uplinks: []string{"aeris0123456789"}},
		{Uplinks: []string{"eth0;flush"}},
		{Uplinks: []string{"eth0", "eth0"}},
		{Uplinks: []string{"eth0"}, Bridges: []string{"aeris0123456789", "aeris0123456789"}},
		{Uplinks: []string{"eth0"}, Bridges: []string{"aeris012345678g"}},
		{Uplinks: []string{"eth0"}, ProtectedSubnets: []netip.Prefix{{}}},
		{Uplinks: []string{"eth0"}, ProtectedSubnets: []netip.Prefix{netip.MustParsePrefix("10.0.0.1/8")}},
	}
	for _, config := range tests {
		if _, err := Transaction(config); err == nil {
			t.Fatalf("accepted unsafe configuration %#v", config)
		}
	}
}

func TestNftTransactionSyntax(t *testing.T) {
	if os.Getenv("AERIS_TEST_NFT_SYNTAX") != "1" {
		t.Skip("set AERIS_TEST_NFT_SYNTAX=1 on a disposable Linux host with nftables")
	}
	for _, config := range []Config{
		{Uplinks: []string{"eth0"}},
		{Uplinks: []string{"eth0"}, Bridges: []string{"aeris0123456789", "aerisabcdef1234"},
			ProtectedSubnets: []netip.Prefix{netip.MustParsePrefix("8.8.8.0/24"), netip.MustParsePrefix("2001:4860::/32")}},
	} {
		script, err := transaction(config, false)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("nft", "-c", "-f", "-")
		cmd.Stdin = strings.NewReader(script)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("nft rejected policy: %v: %s", err, output)
		}
	}
}

func TestTransactionFencesUnknownBridgesAndProtectedNetworks(t *testing.T) {
	script, err := Transaction(Config{
		Bridges:          []string{"aeris0123456789", "aerisabcdef1234"},
		Uplinks:          []string{"eth1", "eth0"},
		ProtectedSubnets: []netip.Prefix{netip.MustParsePrefix("8.8.8.0/24"), netip.MustParsePrefix("2001:4860::/32")},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{
		`prerouting iifname "aeris*" iifname != { "aeris0123456789", "aerisabcdef1234" } drop`,
		`forward iifname . oifname { "aeris0123456789" . "aeris0123456789", "aerisabcdef1234" . "aerisabcdef1234" } accept`,
		`fib daddr type local drop`, `input iifname "aeris*" drop`,
		`8.8.8.0/24`, `168.63.129.16/32`, `169.254.0.0/16`, `2001:4860::/32`,
		`2001::/23`, `2002::/16`, `3fff::/20`, `ip6 daddr != 2000::/3 drop`,
		`oifname != { "eth0", "eth1" } drop`,
	} {
		if !strings.Contains(script, required) {
			t.Errorf("missing policy rule %q", required)
		}
	}
	if strings.Contains(script, `"aeris0123456789" . "aerisabcdef1234"`) {
		t.Fatal("policy permits cross-environment bridge access")
	}
}

func TestReplacementTransactionDeletesExistingPolicyFirst(t *testing.T) {
	script, err := transaction(Config{Uplinks: []string{"eth0"}}, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(script, "delete table inet aeris_isolation\nadd table inet aeris_isolation\n") {
		t.Fatalf("replacement does not atomically replace the existing table: %s", script)
	}
	if strings.Count(script, "add table inet aeris_isolation") != 1 {
		t.Fatalf("replacement adds the table more than once: %s", script)
	}
}

func TestEmptyBridgeListQuarantinesManagedInterfaces(t *testing.T) {
	script, err := Transaction(Config{Uplinks: []string{"eth0"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, chain := range []string{"prerouting", "input", "forward"} {
		if !strings.Contains(script, chain+` iifname "aeris*" drop`) {
			t.Fatalf("%s does not quarantine unregistered bridges", chain)
		}
	}
}
