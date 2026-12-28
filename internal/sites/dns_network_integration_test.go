package sites

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/networkguard"
	"github.com/mirror-and-mountain/aeris-worker/internal/stack"
)

func TestDockerManagedDNSDaemonRestart(t *testing.T) {
	if os.Getenv("AERIS_TEST_DNS_RESTART") != "1" {
		t.Skip("set AERIS_TEST_DNS_RESTART=1 only on a disposable Linux VM")
	}
	if os.Geteuid() != 0 {
		t.Fatal("Docker restart integration requires root")
	}
	image := os.Getenv("AERIS_TEST_DNS_IMAGE")
	if image == "" {
		t.Fatal("set AERIS_TEST_DNS_IMAGE to a locally available image with sleep")
	}
	binary := os.Getenv("AERIS_TEST_DNS_PROXY_BINARY")
	if info, err := os.Stat(binary); err != nil || !filepath.IsAbs(binary) || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		t.Fatal("set AERIS_TEST_DNS_PROXY_BINARY to an absolute, executable worker binary")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	run := func(name string, args ...string) (string, error) {
		output, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
		return strings.TrimSpace(string(output)), err
	}
	must := func(name string, args ...string) string {
		t.Helper()
		output, err := run(name, args...)
		if err != nil {
			t.Fatalf("%s %v: %v: %s", name, args, err, output)
		}
		return output
	}
	must("systemctl", "is-active", "--quiet", "docker")
	if existing := must("docker", "ps", "-aq"); existing != "" {
		t.Fatalf("refusing to restart Docker with pre-existing containers: %s", existing)
	}
	must("docker", "image", "inspect", image)
	suffix, err := randomHex(6)
	if err != nil {
		t.Fatal(err)
	}
	project := "aeris-dns-restart-" + suffix
	network := project + "-net"
	bridge, err := networkguard.BridgeForProject(project)
	if err != nil {
		t.Fatal(err)
	}
	proxy, dynamic := project+"-dns-proxy-1", project+"-dynamic-1"
	t.Cleanup(func() {
		if output, err := exec.Command("systemctl", "start", "docker").CombinedOutput(); err != nil {
			t.Errorf("restore Docker service: %v: %s", err, output)
			return
		}
		for _, name := range []string{proxy, dynamic} {
			if exec.Command("docker", "inspect", name).Run() == nil {
				if output, err := exec.Command("docker", "rm", "-f", name).CombinedOutput(); err != nil {
					t.Errorf("remove test container %s: %v: %s", name, err, output)
				}
			}
		}
		if exec.Command("docker", "network", "inspect", network).Run() == nil {
			if output, err := exec.Command("docker", "network", "rm", network).CombinedOutput(); err != nil {
				t.Errorf("remove test network: %v: %s", err, output)
			}
		}
	})
	address, err := ensureDNSNetwork(ctx, "docker", project, network, bridge, false, "")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	compose := filepath.Join(dir, "compose.yaml")
	resolver := filepath.Join(dir, "resolv.conf")
	if err := os.WriteFile(resolver, []byte("nameserver "+address.String()+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`services:
  dns-proxy:
    image: %s
    entrypoint: ["/opt/aeris/aeris"]
    command: ["dns-proxy"]
    volumes:
      - type: bind
        source: %s
        target: /opt/aeris/aeris
        read_only: true
    restart: unless-stopped
    networks:
      default:
        ipv4_address: %s
  dynamic:
    image: %s
    command: ["sleep", "3600"]
    restart: unless-stopped
    volumes:
      - type: bind
        source: %s
        target: /etc/resolv.conf
        read_only: true
networks:
  default:
    name: %s
`, strconv.Quote(image), strconv.Quote(binary), strconv.Quote(address.String()), strconv.Quote(image), strconv.Quote(resolver), strconv.Quote(network))
	if err := os.WriteFile(compose, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	must("docker", "compose", "-p", project, "-f", compose, "up", "-d")
	check := func() {
		t.Helper()
		for _, name := range []string{proxy, dynamic} {
			running := false
			for i := 0; i < 50; i++ {
				if must("docker", "inspect", "-f", "{{.State.Running}}", name) == "true" {
					running = true
					break
				}
				time.Sleep(200 * time.Millisecond)
			}
			if !running {
				t.Fatalf("container %s did not start", name)
			}
		}
		proxyIP := must("docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", proxy)
		dynamicIP := must("docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", dynamic)
		if proxyIP != address.String() || dynamicIP == proxyIP {
			t.Fatalf("unexpected addresses: proxy=%s dynamic=%s expected proxy=%s", proxyIP, dynamicIP, address)
		}
		output, err := run("docker", "exec", dynamic, "nslookup", "-timeout=2", "-retry=1", "dynamic")
		if err != nil || !strings.Contains(output, dynamicIP) {
			t.Fatalf("DNS did not resolve the service through the proxy: %v: %s", err, output)
		}
	}
	check()
	must("docker", "stop", "-t", "1", proxy, dynamic)
	must("docker", "start", dynamic)
	must("docker", "start", proxy)
	check()
	must("systemctl", "restart", "docker")
	must("docker", "info")
	check()
}

func TestDockerManagedDNSLegacyNetworkRecovery(t *testing.T) {
	if os.Getenv("AERIS_TEST_DNS_RESTART") != "1" {
		t.Skip("set AERIS_TEST_DNS_RESTART=1 only on a disposable Linux VM")
	}
	if os.Geteuid() != 0 {
		t.Fatal("Docker integration requires root")
	}
	suffix, err := randomHex(6)
	if err != nil {
		t.Fatal(err)
	}
	slug := "dns-legacy"
	project := "aeris-" + slug + "-" + suffix
	network := project + "-net"
	volume := project + "-data"
	wordpress := project + "-" + appService + "-1"
	mariadb := project + "-" + databaseService + "-1"
	proxy := project + "-dns-proxy-1"
	bridge, err := networkguard.BridgeForProject(project)
	if err != nil {
		t.Fatal(err)
	}
	create := exec.Command("docker", "network", "create", "--driver", "bridge",
		"--label", "com.docker.compose.project="+project,
		"--label", "com.docker.compose.network=default",
		"--opt", "com.docker.network.bridge.name="+bridge, network)
	if output, err := create.CombinedOutput(); err != nil {
		t.Fatalf("create legacy network: %v: %s", err, output)
	}
	t.Cleanup(func() {
		for _, name := range []string{wordpress, mariadb, proxy} {
			if exec.Command("docker", "inspect", name).Run() == nil {
				if output, err := exec.Command("docker", "rm", "-f", name).CombinedOutput(); err != nil {
					t.Errorf("remove test container %s: %v: %s", name, err, output)
				}
			}
		}
		if exec.Command("docker", "network", "inspect", network).Run() == nil {
			if output, err := exec.Command("docker", "network", "rm", network).CombinedOutput(); err != nil {
				t.Errorf("remove test network: %v: %s", err, output)
			}
		}
		if exec.Command("docker", "volume", "inspect", volume).Run() == nil {
			if output, err := exec.Command("docker", "volume", "rm", volume).CombinedOutput(); err != nil {
				t.Errorf("remove test volume: %v: %s", err, output)
			}
		}
	})
	ctx := context.Background()
	m := newTestManager(t, commandRunner{})
	t.Setenv("AERIS_DNS_ENABLED", "true")
	t.Setenv("AERIS_WORKER_BINARY", "/bin/true")
	m.engine = "docker"
	root := stack.Dir(m.root, "meros")
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	files := filepath.Join(m.root, slug, "files")
	if err := os.MkdirAll(files, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(files, "marker")
	if err := os.WriteFile(marker, []byte("retained"), 0600); err != nil {
		t.Fatal(err)
	}
	image := os.Getenv("AERIS_TEST_DNS_IMAGE")
	if image == "" {
		t.Fatal("set AERIS_TEST_DNS_IMAGE to a locally available image with sleep")
	}
	base := filepath.Join(root, "compose.yaml")
	config := fmt.Sprintf(`services:
  wordpress:
    image: %s
    command: ["sleep", "3600"]
    volumes: ["data:/data"]
  mariadb:
    image: %s
    command: ["sleep", "3600"]
networks:
  default:
    name: %s
volumes:
  data:
    name: %s
`, strconv.Quote(image), strconv.Quote(image), strconv.Quote(network), strconv.Quote(volume))
	overlay := fmt.Sprintf(`services:
  dns-proxy:
    image: %s
    command: ["sleep", "3600"]
    healthcheck:
      test: ["CMD", "true"]
      interval: 1s
      timeout: 1s
      retries: 5
    networks:
      default:
        ipv4_address: ${AERIS_DNS_PROXY_IP}
`, strconv.Quote(image))
	for name, content := range map[string]string{
		"compose.yaml":          config,
		"compose.dns.yaml":      overlay,
		"compose.dns.base.yaml": "services: {}\n",
		"compose.dns.dev.yaml":  "services: {}\n",
		"compose.dev.yaml":      "services: {}\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(name string, args ...string) {
		t.Helper()
		if output, err := exec.Command(name, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %v: %s", name, args, err, output)
		}
	}
	run("docker", "compose", "-p", project, "-f", base, "up", "-d", appService)
	run("docker", "compose", "-p", project, "-f", base, "up", "-d", databaseService)
	run("docker", "exec", wordpress, "sh", "-c", "echo retained > /data/marker")
	address, err := ensureDNSNetwork(ctx, "docker", project, network, bridge, true, "")
	if err != nil {
		t.Fatal(err)
	}
	assigned, err := exec.Command("docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", wordpress).Output()
	if err != nil || strings.TrimSpace(string(assigned)) != address.String() {
		t.Fatalf("legacy network did not reproduce the address collision: %q, %v", assigned, err)
	}
	env := append(os.Environ(),
		"AERIS_DNS_ENABLED=true", "AERIS_WORKER_BINARY=/bin/true",
		"AERIS_NETWORK_NAME="+network, "AERIS_NETWORK_BRIDGE="+bridge, "SITE_FILES_PATH="+files)
	args := []string{"compose", "-p", project, "-f", base}
	if _, _, err := prepareDNSCompose(ctx, "docker", append(append([]string{}, args...), "up", "-d"), env); err == nil {
		t.Fatal("legacy network was accepted for container startup")
	}
	rec := record{Site: Site{Application: "meros", Slug: slug, Environment: "staging", Status: "ready", Resources: DefaultAllocation("staging")},
		Project: project, NetworkBridge: bridge, DNSProxyEnabled: true}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	observed, err := m.Get(slug)
	if err != nil || observed.Status != "failed" {
		t.Fatalf("observe DNS failure: %#v, %v", observed, err)
	}
	saved, err := m.readRecord(slug)
	if err != nil || saved.Status != "ready" {
		t.Fatalf("DNS observation changed durable state: %#v, %v", saved, err)
	}
	removed, err := m.Operate(slug, "remove")
	if err != nil || removed.Status != "removed" {
		t.Fatalf("remove legacy environment: %#v, %v", removed, err)
	}
	run("docker", "volume", "inspect", volume)
	started, err := m.Operate(slug, "start")
	if err != nil || started.Status != "ready" {
		t.Fatalf("start replacement environment: %#v, %v", started, err)
	}
	run("docker", "exec", wordpress, "test", "-f", "/data/marker")
	if data, err := os.ReadFile(marker); err != nil || string(data) != "retained" {
		t.Fatalf("site files were not preserved: %q, %v", data, err)
	}
}
