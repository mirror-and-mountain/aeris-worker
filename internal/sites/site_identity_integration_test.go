package sites

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/networkguard"
)

type sandboxSmokeRunner struct {
	*runtimeSmokeRunner
	overlay, setupOverlay string
}

func (r *sandboxSmokeRunner) Run(ctx context.Context, engine string, args, env []string, output io.Writer) error {
	if len(args) > 0 && args[0] == "compose" {
		overrides := []string{"-f", r.overlay}
		i := 1
		for i+1 < len(args) && (args[i] == "-p" || args[i] == "-f" || args[i] == "--profile") {
			if args[i] == "-f" && strings.HasSuffix(args[i+1], "compose.setup.yaml") {
				overrides = append(overrides, "-f", r.setupOverlay)
			}
			i += 2
		}
		command := append([]string{}, args[:i]...)
		command = append(command, overrides...)
		args = append(command, args[i:]...)
	}
	return r.runtimeSmokeRunner.Run(ctx, engine, args, env, output)
}

func TestDockerIdentityCreateSmoke(t *testing.T) {
	if os.Getenv("AERIS_TEST_IDENTITY_CREATE") != "1" {
		t.Skip("set AERIS_TEST_IDENTITY_CREATE=1 for disposable Docker provisioning")
	}
	requireIdentityTestHost(t)
	t.Setenv("AERIS_SITE_ID_START", "540500")
	t.Setenv("AERIS_SITE_ID_END", "540500")
	t.Setenv("AERIS_HOST_CPU_MILLIS", "")
	t.Setenv("AERIS_HOST_MEMORY_MB", "")
	runtimeBase := os.Getenv("AERIS_DOCKER_IDENTITY_RUNTIME_IMAGE")
	devBase := os.Getenv("AERIS_DOCKER_IDENTITY_DEV_IMAGE")
	if runtimeBase == "" {
		runtimeBase = "aeris-site-runtime:33-33"
	}
	if devBase == "" {
		devBase = "aeris-site-dev-tools:33-33"
	}
	for _, image := range []string{runtimeBase, devBase, "mariadb:10.11"} {
		if err := exec.Command("docker", "image", "inspect", image).Run(); err != nil {
			t.Fatalf("identity provisioning requires locally available image %s: %v", image, err)
		}
	}
	suffix, err := randomHex(6)
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	dockerfile := filepath.Join(workspace, "Dockerfile")
	setup := "USER root\nARG WWW_UID\nARG WWW_GID\nRUN docker-php-serversideup-set-id www-data ${WWW_UID}:${WWW_GID} && docker-php-serversideup-set-file-permissions --owner ${WWW_UID}:${WWW_GID}\nUSER www-data\n"
	content := fmt.Sprintf("FROM %s AS runtime\n%sFROM %s AS development-tools\n%sFROM development-tools AS setup\nCOPY --chown=www-data:www-data --chmod=755 meros-setup.sh /usr/local/bin/aeris-site-setup\nWORKDIR /var/www/html\nENTRYPOINT [\"sh\", \"/usr/local/bin/aeris-site-setup\"]\n", runtimeBase, setup, devBase, setup)
	if err := os.WriteFile(dockerfile, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	runner := &runtimeSmokeRunner{dockerfile: dockerfile, image: "aeris-identity-create-runtime-" + suffix,
		devImage: "aeris-identity-create-dev-" + suffix, setupImage: "aeris-identity-create-setup-" + suffix,
		perIdentityImages: true}
	var selectedRunner Runner = runner
	var sandboxDNS, sandboxDNS6 string
	managedDNS := os.Getenv("AERIS_TEST_MANAGED_DNS") == "1"
	if managedDNS {
		binary := filepath.Join(workspace, "aeris")
		build := exec.Command("go", "build", "-o", binary, "../../cmd/aeris")
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if output, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build disposable worker binary: %v: %s", err, output)
		}
		t.Setenv("AERIS_DNS_ENABLED", "true")
		t.Setenv("AERIS_WORKER_BINARY", binary)
		t.Setenv("AERIS_CONTAINER_RUNTIME", "runsc")
	}
	if os.Getenv("AERIS_TEST_GVISOR_DNS") == "1" && !managedDNS {
		network, proxy := "aeris-gvisor-create-"+suffix, "aeris-gvisor-dns-"+suffix
		ipv6Subnet := "fd" + suffix[:2] + ":" + suffix[2:6] + ":" + suffix[6:10] + "::/64"
		if output, err := exec.Command("docker", "network", "create", "--ipv6", "--subnet", ipv6Subnet, network).CombinedOutput(); err != nil {
			t.Fatalf("create disposable sandbox network: %v: %s", err, output)
		}
		t.Cleanup(func() {
			if output, err := exec.Command("docker", "network", "rm", network).CombinedOutput(); err != nil {
				t.Errorf("remove disposable sandbox network: %v: %s", err, output)
			}
		})
		binary := filepath.Join(workspace, "dns-proxy")
		build := exec.Command("go", "build", "-o", binary, "../../cmd/aeris")
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if output, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build disposable DNS proxy: %v: %s", err, output)
		}
		args := []string{"run", "-d", "--rm", "--name", proxy, "--network", network, "--user", "65534:65534",
			"--read-only", "--memory", "64m", "--pids-limit", "64", "--cap-drop", "ALL",
			"--cap-add", "NET_BIND_SERVICE", "--security-opt", "no-new-privileges",
			"--mount", "type=bind,src=" + binary + ",dst=/opt/aeris/dns-proxy,readonly",
			"--entrypoint", "/opt/aeris/dns-proxy", runtimeBase, "dns-proxy"}
		if output, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
			t.Fatalf("start disposable DNS proxy: %v: %s", err, output)
		}
		t.Cleanup(func() {
			if output, err := exec.Command("docker", "rm", "-f", proxy).CombinedOutput(); err != nil {
				t.Errorf("remove disposable DNS proxy: %v: %s", err, output)
			}
		})
		address, err := exec.Command("docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", proxy).Output()
		if err != nil || net.ParseIP(strings.TrimSpace(string(address))).To4() == nil {
			t.Fatalf("inspect disposable DNS proxy address: %q %v", address, err)
		}
		sandboxDNS = strings.TrimSpace(string(address))
		address6, err := exec.Command("docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.GlobalIPv6Address}}{{end}}", proxy).Output()
		ipv6 := net.ParseIP(strings.TrimSpace(string(address6)))
		if err != nil || ipv6 == nil || ipv6.To4() != nil {
			t.Fatalf("inspect disposable DNS proxy IPv6 address: %q %v", address6, err)
		}
		sandboxDNS6 = "[" + strings.TrimSpace(string(address6)) + "]"
		resolver := filepath.Join(workspace, "resolv.conf")
		if err := os.WriteFile(resolver, []byte("nameserver "+sandboxDNS+"\noptions timeout:2 attempts:2\n"), 0644); err != nil {
			t.Fatal(err)
		}
		overlay := filepath.Join(workspace, "sandbox.yaml")
		setupOverlay := filepath.Join(workspace, "sandbox-setup.yaml")
		mount := fmt.Sprintf("    volumes:\n      - type: bind\n        source: %s\n        target: /etc/resolv.conf\n        read_only: true\n", strconv.Quote(resolver))
		overlayData := fmt.Sprintf("services:\n  wordpress:\n    runtime: runsc\n    mem_limit: 1536m\n%s  mariadb:\n    runtime: runsc\nnetworks:\n  default:\n    name: %s\n    external: true\n", mount, strconv.Quote(network))
		setupData := "services:\n  setup:\n    runtime: runsc\n    mem_limit: 1536m\n" + mount
		if err := errors.Join(os.WriteFile(overlay, []byte(overlayData), 0600), os.WriteFile(setupOverlay, []byte(setupData), 0600)); err != nil {
			t.Fatal(err)
		}
		selectedRunner = &sandboxSmokeRunner{runtimeSmokeRunner: runner, overlay: overlay, setupOverlay: setupOverlay}
	}
	templates, err := filepath.Abs("../../deploy")
	if err != nil {
		t.Fatal(err)
	}
	m, err := newManager(context.Background(), filepath.Join(workspace, "state"), templates, "docker", selectedRunner)
	if err != nil {
		t.Fatal(err)
	}
	m.hostBudget = ServiceLimit{CPUMillis: 1000000, MemoryMB: 1000000}
	m.checkReady = m.waitForContainerSite
	networkPolicyTest := os.Getenv("AERIS_TEST_NETWORKGUARD_ENABLED") == "1"
	if networkPolicyTest {
		uplink := os.Getenv("AERIS_TEST_NETWORKGUARD_UPLINK")
		if uplink == "" {
			t.Fatal("set AERIS_TEST_NETWORKGUARD_UPLINK to a public egress interface")
		}
		tables, err := exec.Command("nft", "list", "tables").Output()
		if err != nil {
			t.Fatalf("inspect nftables before provisioning: %v", err)
		}
		for _, line := range strings.Split(string(tables), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 3 && fields[0] == "table" && fields[1] == "inet" && fields[2] == "aeris_isolation" {
				t.Fatal("refusing to overwrite an existing Aeris isolation policy")
			}
		}
		t.Setenv("AERIS_DATA_DIR", m.root)
		t.Setenv("AERIS_NETWORKGUARD_ENABLED", "true")
		t.Setenv("AERIS_NETWORKGUARD_UPLINKS", uplink)
	}
	t.Cleanup(func() {
		m.jobs.Wait()
		if rec, err := m.emergencyRecord("identity-create"); err == nil {
			if err := m.runLifecycle(rec, []string{"down", "--volumes", "--remove-orphans"}); err != nil {
				t.Errorf("cleanup disposable project: %v", err)
			}
		}
		if err := m.Close(); err != nil {
			t.Error(err)
		}
		if networkPolicyTest {
			if err := networkguard.Remove(context.Background()); err != nil {
				t.Errorf("remove disposable network policy: %v", err)
			}
		}
		for _, prefix := range []string{runner.image, runner.devImage, runner.setupImage} {
			image := prefix + ":540500-540500"
			if err := exec.Command("docker", "image", "inspect", image).Run(); err == nil {
				if output, err := exec.Command("docker", "image", "rm", image).CombinedOutput(); err != nil {
					t.Errorf("remove disposable image %s: %v: %s", image, err, output)
				}
			}
		}
	})
	allocation := DefaultAllocation("production")
	allocation.Setup = ServiceLimit{CPUMillis: 1000, MemoryMB: 1024}
	req := validRequest(t)
	req.Slug, req.ThemeSlug, req.Environment, req.Resources = "identity-create", "identity-create", "production", &allocation
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	rec, err := m.readRecord(req.Slug)
	if err != nil || rec.Status != "ready" || rec.Identity == nil {
		log, _ := os.ReadFile(filepath.Join(m.root, req.Slug, "provision.log"))
		var dnsDiagnostics string
		if managedDNS {
			name := rec.Project + "-dns-proxy-1"
			dnsLog, logErr := exec.Command("docker", "logs", name).CombinedOutput()
			dnsDiagnostics = fmt.Sprintf("\nDNS proxy logs (%v):\n%s", logErr, dnsLog)
		}
		t.Fatalf("identity provisioning failed: %s %v\n%s%s", rec.Status, err, log, dnsDiagnostics)
	}
	info, err := os.Stat(filepath.Join(m.root, rec.Slug, "files"))
	if err != nil {
		t.Fatal(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != rec.Identity.ID || stat.Gid != rec.Identity.ID || info.Mode().Perm() != 0700 {
		t.Fatal("provisioned files have incorrect ownership or permissions")
	}
	id := strconv.FormatUint(uint64(rec.Identity.ID), 10)
	var output strings.Builder
	if err := m.runSyncCommand(m.ctx, rec, []string{"exec", "-T", appService, "sh", "-c",
		`test "$(id -u)" = "$1" && test "$(id -g)" = "$1" && wp --path=/var/www/html/public core is-installed`,
		"identity-create", id}, &output); err != nil {
		t.Fatalf("running WordPress did not use its identity: %v: %s", err, output.String())
	}
	if managedDNS {
		name := rec.Project + "-dns-proxy-1"
		output, err := exec.Command("docker", "ps", "-q", "--filter", "name=^/"+name+"$").Output()
		if err != nil || strings.TrimSpace(string(output)) == "" {
			t.Fatalf("managed DNS proxy container %s is not running: %v", name, err)
		}
		container := strings.TrimSpace(string(output))
		address, err := exec.Command("docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", container).Output()
		if err != nil || net.ParseIP(strings.TrimSpace(string(address))).To4() == nil {
			t.Fatalf("inspect managed DNS proxy address: %q %v", address, err)
		}
		sandboxDNS = strings.TrimSpace(string(address))
		var resolverOutput strings.Builder
		if err := m.runSyncCommand(m.ctx, rec, []string{"exec", "-T", appService, "cat", "/etc/resolv.conf"}, &resolverOutput); err != nil ||
			!strings.Contains(resolverOutput.String(), "nameserver "+sandboxDNS) {
			t.Fatalf("WordPress did not receive the managed DNS resolver: %v: %s", err, resolverOutput.String())
		}
	}
	if os.Getenv("AERIS_TEST_GVISOR_DNS") == "1" || managedDNS {
		for _, service := range []string{appService, databaseService} {
			output.Reset()
			if err := m.runSyncCommand(m.ctx, rec, []string{"ps", "-q", service}, &output); err != nil {
				t.Fatalf("inspect %s container: %v", service, err)
			}
			container := strings.TrimSpace(output.String())
			actual, err := exec.Command("docker", "inspect", "-f", "{{.HostConfig.Runtime}}", container).Output()
			if err != nil || strings.TrimSpace(string(actual)) != "runsc" {
				t.Fatalf("%s did not use runsc: %q %v", service, actual, err)
			}
		}
		if managedDNS {
			name := rec.Project + "-dns-proxy-1"
			container, err := exec.Command("docker", "ps", "-q", "--filter", "name=^/"+name+"$").Output()
			if err != nil {
				t.Fatalf("find managed DNS proxy: %v", err)
			}
			actual, err := exec.Command("docker", "inspect", "-f", "{{.HostConfig.Runtime}}", strings.TrimSpace(string(container))).Output()
			if err != nil || strings.TrimSpace(string(actual)) != "runc" {
				t.Fatalf("DNS proxy did not use runc: %q %v", actual, err)
			}
		}
		query := `$q=pack("nnnnnn",0x1234,0x0100,1,0,0,0);foreach(explode(".",$argv[1]) as $label){$q.=chr(strlen($label)).$label;}$q.="\0".pack("nn",1,1);$s=stream_socket_client($argv[2]."://".$argv[3].":53",$errno,$error,5);if(!$s){fwrite(STDERR,$error);exit(1);}stream_set_timeout($s,5);if($argv[2]==="tcp"){fwrite($s,pack("n",strlen($q)).$q);$h=stream_get_contents($s,2);if(strlen($h)!==2){exit(2);}$length=unpack("n",$h)[1];$r=stream_get_contents($s,$length);}else{fwrite($s,$q);$r=fread($s,65535);}if(strlen($r)<12){exit(3);}$h=unpack("nid/nflags/nqd/nan/nns/nar",$r);if($h["id"]!==0x1234||($h["flags"]&0x800f)!==0x8000||$h["an"]<1){fwrite(STDERR,bin2hex($r));exit(4);}`
		for _, name := range []string{databaseService, "api.wordpress.org"} {
			for _, protocol := range []string{"udp", "tcp"} {
				addresses := []string{sandboxDNS}
				if sandboxDNS6 != "" {
					addresses = append(addresses, sandboxDNS6)
				}
				for _, address := range addresses {
					output.Reset()
					if err := m.runSyncCommand(m.ctx, rec, []string{"exec", "-T", appService, "php", "-r", query, name, protocol, address}, &output); err != nil {
						t.Fatalf("sandbox DNS %s lookup for %s via %s failed: %v: %s", protocol, name, address, err, output.String())
					}
				}
			}
		}
	}
}
