package sites

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"
)

func TestDNSAddressRangeReservesProxyOutsideDynamicPool(t *testing.T) {
	tests := []struct {
		subnet, gateway, address, pool string
	}{
		{"172.18.0.0/16", "172.18.0.1", "172.18.0.2", "172.18.128.0/17"},
		{"10.1.2.0/24", "10.1.2.1", "10.1.2.2", "10.1.2.128/25"},
		{"10.1.2.32/27", "10.1.2.33", "10.1.2.34", "10.1.2.48/28"},
	}
	for _, tt := range tests {
		address, pool, err := dnsAddressRange(tt.subnet, tt.gateway)
		if err != nil || address.String() != tt.address || pool.String() != tt.pool {
			t.Fatalf("dnsAddressRange(%q, %q) = %s, %s, %v", tt.subnet, tt.gateway, address, pool, err)
		}
	}
	for _, tt := range [][2]string{
		{"10.1.2.0/28", "10.1.2.1"},
		{"10.1.2.0/24", "10.1.2.128"},
		{"10.1.2.0/24", "10.1.3.1"},
		{"fd00::/64", "fd00::1"},
	} {
		if _, _, err := dnsAddressRange(tt[0], tt[1]); err == nil {
			t.Fatalf("accepted unsafe subnet and gateway %q, %q", tt[0], tt[1])
		}
	}
}

func TestMinimumMTUUsesTheSmallestConfiguredUplink(t *testing.T) {
	mtu, err := minimumMTU([]int{1500, 1430, 9000})
	if err != nil || mtu != 1430 {
		t.Fatalf("minimumMTU returned %d, %v; want 1430", mtu, err)
	}
	for _, invalid := range [][]int{nil, {575}, {1500, 575}, {65536}} {
		if _, err := minimumMTU(invalid); err == nil {
			t.Fatalf("minimumMTU accepted invalid MTUs %v", invalid)
		}
	}
}

func TestWriteDNSResolverPublishesPrivateSiteResolver(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	files := filepath.Join(root, "files")
	if err := os.Mkdir(files, 0700); err != nil {
		t.Fatal(err)
	}
	resolver, err := writeDNSResolver(files, netip.MustParseAddr("172.18.0.2"))
	if err != nil {
		t.Fatal(err)
	}
	if resolver != filepath.Join(root, "dns.resolv.conf") {
		t.Fatalf("unexpected resolver path: %s", resolver)
	}
	info, err := os.Stat(resolver)
	if err != nil || info.Mode().Perm() != 0644 {
		t.Fatalf("resolver permissions: %v %v", info, err)
	}
	content, err := os.ReadFile(resolver)
	if err != nil || string(content) != "nameserver 172.18.0.2\noptions timeout:2 attempts:2\n" {
		t.Fatalf("resolver contents: %q %v", content, err)
	}
}

func TestWriteDNSResolverRejectsUnsafePathAndAddress(t *testing.T) {
	root := t.TempDir()
	if _, err := writeDNSResolver(filepath.Join(root, "missing"), netip.MustParseAddr("172.18.0.2")); err == nil {
		t.Fatal("missing site-files directory was accepted")
	}
	files := filepath.Join(root, "files")
	if err := os.Mkdir(files, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := writeDNSResolver(files, netip.MustParseAddr("2001:db8::2")); err == nil {
		t.Fatal("IPv6 proxy address was accepted")
	}
}
