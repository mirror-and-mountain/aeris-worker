package sites

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"
)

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
