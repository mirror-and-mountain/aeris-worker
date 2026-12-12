package networkguard

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDockerPolicyDaemonRestart(t *testing.T) {
	if os.Getenv("AERIS_TEST_NETWORKGUARD_RESTART") != "1" {
		t.Skip("set AERIS_TEST_NETWORKGUARD_RESTART=1 only on a disposable Linux VM")
	}
	if os.Geteuid() != 0 {
		t.Fatal("Docker restart integration requires root")
	}
	image := os.Getenv("AERIS_TEST_NETWORKGUARD_IMAGE")
	if image == "" {
		t.Fatal("set AERIS_TEST_NETWORKGUARD_IMAGE to a local PHP image")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	run := func(name string, args ...string) ([]byte, error) {
		t.Helper()
		return exec.CommandContext(ctx, name, args...).CombinedOutput()
	}
	must := func(name string, args ...string) string {
		t.Helper()
		output, err := run(name, args...)
		if err != nil {
			t.Fatalf("%s %v: %v: %s", name, args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	cleanup := func(name string, args ...string) {
		t.Helper()
		t.Cleanup(func() {
			output, err := exec.Command(name, args...).CombinedOutput()
			if err != nil {
				t.Errorf("cleanup %s %v: %v: %s", name, args, err, output)
			}
		})
	}
	must("systemctl", "is-active", "--quiet", "docker.service")
	if containers := must("docker", "ps", "-aq"); containers != "" {
		t.Fatalf("refusing to restart Docker with pre-existing containers: %s", containers)
	}
	var random [5]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	suffix := hex.EncodeToString(random[:])
	network, bridge := "aeris-restart-test-"+suffix, "aeris"+suffix
	table := "aeris_restart_" + suffix
	if _, err := run("nft", "list", "table", "inet", table); err == nil {
		t.Fatal("disposable nftables table already exists")
	}
	must("docker", "network", "create", "--opt", "com.docker.network.bridge.name="+bridge, network)
	cleanup("docker", "network", "rm", network)
	gateway := must("docker", "network", "inspect", "-f", "{{range .IPAM.Config}}{{.Gateway}}{{end}}", network)
	if net.ParseIP(gateway).To4() == nil {
		t.Fatalf("invalid Docker IPv4 gateway %q", gateway)
	}
	listener, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	probeCode := `$s=@stream_socket_client("tcp://".$argv[1].":".$argv[2],$n,$e,1);if(!$s)exit(1);fclose($s);`
	probe := func() error {
		t.Helper()
		output, err := run("docker", "run", "--rm", "--network", network, "--entrypoint", "php",
			image, "-r", probeCode, gateway, port)
		if err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("Docker probe failed unexpectedly: %v: %s", err, output)
			}
		}
		return err
	}
	if err := probe(); err != nil {
		t.Fatalf("host service is not reachable before policy: %v", err)
	}
	script, err := transaction(Config{Bridges: []string{bridge}, Uplinks: []string{"eth0"}}, false)
	if err != nil {
		t.Fatal(err)
	}
	script = strings.ReplaceAll(script, "aeris_isolation", table)
	nft := exec.CommandContext(ctx, "nft", "-f", "-")
	nft.Stdin = strings.NewReader(script)
	if output, err := nft.CombinedOutput(); err != nil {
		t.Fatalf("install disposable firewall: %v: %s", err, output)
	}
	cleanup("nft", "delete", "table", "inet", table)
	client := "aeris-restart-client-" + suffix
	code := `while(true){$s=@stream_socket_client("tcp://".$argv[1].":".$argv[2],$n,$e,1);echo $s?"ALLOWED\n":"denied\n";fflush(STDOUT);if($s)fclose($s);usleep(200000);}`
	must("docker", "run", "-d", "--name", client, "--restart", "unless-stopped", "--network", network,
		"--entrypoint", "php", image, "-r", code, gateway, port)
	cleanup("docker", "rm", "-f", client)
	time.Sleep(time.Second)
	before := must("docker", "logs", client)
	if !strings.Contains(before, "denied") || strings.Contains(before, "ALLOWED") {
		t.Fatalf("unexpected client behavior before restart: %s", before)
	}
	t.Cleanup(func() {
		output, err := exec.Command("systemctl", "start", "docker.service").CombinedOutput()
		if err != nil {
			t.Errorf("restore Docker service: %v: %s", err, output)
		}
	})
	must("systemctl", "restart", "docker.service")
	must("docker", "info")
	running := false
	for i := 0; i < 50; i++ {
		if must("docker", "inspect", "-f", "{{.State.Running}}", client) == "true" {
			running = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !running {
		t.Fatal("managed container did not restart")
	}
	must("nft", "list", "table", "inet", table)
	after := ""
	for i := 0; i < 50; i++ {
		after = must("docker", "logs", client)
		if strings.Count(after, "denied") > strings.Count(before, "denied") || strings.Contains(after, "ALLOWED") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if strings.Count(after, "denied") <= strings.Count(before, "denied") || strings.Contains(after, "ALLOWED") {
		t.Fatalf("policy did not hold across Docker restart: %s", after)
	}
	if err := probe(); err == nil {
		t.Fatal("host service became reachable after Docker restart")
	}
}
