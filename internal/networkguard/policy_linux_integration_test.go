package networkguard

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDockerPolicyIsolation(t *testing.T) {
	if os.Getenv("AERIS_TEST_NETWORKGUARD_DOCKER") != "1" {
		t.Skip("set AERIS_TEST_NETWORKGUARD_DOCKER=1 on a disposable Linux Docker host")
	}
	if os.Geteuid() != 0 {
		t.Fatal("firewall integration requires root")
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
	random := func() string {
		t.Helper()
		var data [5]byte
		if _, err := rand.Read(data[:]); err != nil {
			t.Fatal(err)
		}
		return hex.EncodeToString(data[:])
	}
	suffix := random()
	table := "aeris_probe_" + suffix
	if _, err := run("nft", "list", "table", "inet", table); err == nil {
		t.Fatal("disposable nftables table already exists")
	}
	network := "aeris-guard-test-" + suffix
	bridge := "aeris" + suffix
	subnet6 := "fd" + suffix[:2] + ":" + suffix[2:6] + ":" + suffix[6:] + "::/64"
	must("docker", "network", "create", "--ipv6", "--subnet", subnet6,
		"--opt", "com.docker.network.bridge.name="+bridge, network)
	cleanup("docker", "network", "rm", network)
	server := "aeris-guard-server-" + suffix
	const servicePort = "39295"
	must("docker", "run", "-d", "--name", server, "--network", network, "-p", "127.0.0.1::"+servicePort,
		"--entrypoint", "php", image, "-S", "[::]:"+servicePort)
	cleanup("docker", "rm", "-f", server)
	origin := must("docker", "port", server, servicePort+"/tcp")
	if host, _, err := net.SplitHostPort(origin); err != nil || host != "127.0.0.1" {
		t.Fatalf("unexpected published test origin: %q %v", origin, err)
	}
	checkIngress := func() {
		t.Helper()
		client := &http.Client{Timeout: 5 * time.Second}
		response, err := client.Get("http://" + origin + "/")
		if err != nil {
			t.Fatalf("host cannot reach published site origin: %v", err)
		}
		_ = response.Body.Close()
	}
	addresses := strings.Fields(must("docker", "network", "inspect", "-f",
		"{{range .IPAM.Config}}{{.Gateway}} {{end}}", network))
	var gateway4, gateway6 string
	for _, address := range addresses {
		ip := net.ParseIP(address)
		if ip == nil {
			t.Fatalf("invalid Docker gateway %q", address)
		}
		if ip.To4() != nil {
			gateway4 = address
		} else {
			gateway6 = address
		}
	}
	if gateway4 == "" || gateway6 == "" {
		t.Fatalf("network lacks dual-stack gateways: %v", addresses)
	}
	subnets := strings.Fields(must("docker", "network", "inspect", "-f",
		"{{range .IPAM.Config}}{{.Subnet}} {{end}}", network))
	var subnet4 string
	for _, subnet := range subnets {
		prefix, err := netip.ParsePrefix(subnet)
		if err != nil {
			t.Fatalf("invalid Docker subnet %q: %v", subnet, err)
		}
		if prefix.Addr().Is4() {
			subnet4 = subnet
		}
	}
	if subnet4 == "" {
		t.Fatal("network lacks an IPv4 subnet")
	}
	server4 := must("docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", server)
	server6 := must("docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.GlobalIPv6Address}}{{end}}", server)
	peerSuffix := random()
	peerNetwork := "aeris-guard-peer-" + peerSuffix
	peerBridge := "aerx" + peerSuffix
	peerSubnet4 := "8.44.111.0/24"
	peerSubnet6 := "2001:4860:beef::/64"
	must("docker", "network", "create", "--ipv6", "--subnet", peerSubnet4, "--subnet", peerSubnet6,
		"--opt", "com.docker.network.bridge.name="+peerBridge, peerNetwork)
	cleanup("docker", "network", "rm", peerNetwork)
	peerServer := "aeris-guard-peer-server-" + peerSuffix
	must("docker", "run", "-d", "--name", peerServer, "--network", peerNetwork,
		"--entrypoint", "php", image, "-S", "[::]:"+servicePort)
	cleanup("docker", "rm", "-f", peerServer)
	peer4 := must("docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", peerServer)
	peer6 := must("docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.GlobalIPv6Address}}{{end}}", peerServer)
	for _, command := range []string{"iptables", "ip6tables"} {
		for _, pair := range [][2]string{{bridge, peerBridge}, {peerBridge, bridge}} {
			must(command, "-I", "FORWARD", "1", "-i", pair[0], "-o", pair[1], "-j", "ACCEPT")
			cleanup(command, "-D", "FORWARD", "-i", pair[0], "-o", pair[1], "-j", "ACCEPT")
		}
	}
	for _, rule := range []struct {
		command, source, destination string
	}{
		{"iptables", bridge, peerSubnet4}, {"iptables", peerBridge, subnet4},
		{"ip6tables", bridge, peerSubnet6}, {"ip6tables", peerBridge, subnet6},
	} {
		must(rule.command, "-t", "raw", "-I", "PREROUTING", "1", "-i", rule.source, "-d", rule.destination, "-j", "ACCEPT")
		cleanup(rule.command, "-t", "raw", "-D", "PREROUTING", "-i", rule.source, "-d", rule.destination, "-j", "ACCEPT")
	}
	listener4, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener4.Close()
	listener6, err := net.Listen("tcp6", "[::]:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener6.Close()
	for _, listener := range []net.Listener{listener4, listener6} {
		go func(l net.Listener) {
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				go func() {
					defer conn.Close()
					_, _ = io.Copy(conn, conn)
				}()
			}
		}(listener)
	}
	udp4, err := net.ListenPacket("udp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udp4.Close()
	udp6, err := net.ListenPacket("udp6", "[::]:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udp6.Close()
	for _, listener := range []net.PacketConn{udp4, udp6} {
		go func(l net.PacketConn) {
			buffer := make([]byte, 16)
			for {
				n, address, err := l.ReadFrom(buffer)
				if err != nil {
					return
				}
				_, _ = l.WriteTo(buffer[:n], address)
			}
		}(listener)
	}
	port4 := strconv.Itoa(listener4.Addr().(*net.TCPAddr).Port)
	port6 := strconv.Itoa(listener6.Addr().(*net.TCPAddr).Port)
	loopback := must("ip", "-o", "address", "show", "dev", "lo")
	for _, alias := range []string{"169.254.169.254/32", "fd00:ec2::254/128", "8.44.112.1/32", "2001:4860:beef:1::1/128"} {
		if strings.Contains(loopback, alias) {
			t.Fatalf("refusing to alter existing metadata probe address %s", alias)
		}
		must("ip", "address", "add", alias, "dev", "lo")
		cleanup("ip", "address", "del", alias, "dev", "lo")
	}
	probeNetwork := func(runtime, clientNetwork, address, port string) error {
		t.Helper()
		code := `$s=@stream_socket_client("tcp://".$argv[1].":".$argv[2],$n,$e,2);if(!$s){exit(1);}fclose($s);`
		output, err := run("docker", "run", "--rm", "--runtime", runtime, "--network", clientNetwork,
			"--entrypoint", "php", image, "-r", code, address, port)
		if err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("Docker probe failed unexpectedly: %v: %s", err, output)
			}
		}
		return err
	}
	probe := func(runtime, address, port string) error {
		return probeNetwork(runtime, network, address, port)
	}
	probeUDP := func(runtime, address, port string) error {
		t.Helper()
		code := `$s=@stream_socket_client("udp://".$argv[1].":".$argv[2],$n,$e,2);if(!$s)exit(1);stream_set_timeout($s,2);fwrite($s,"p");if(fread($s,1)!=="p")exit(1);`
		output, err := run("docker", "run", "--rm", "--runtime", runtime, "--network", network,
			"--entrypoint", "php", image, "-r", code, address, port)
		if err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("Docker UDP probe failed unexpectedly: %v: %s", err, output)
			}
		}
		return err
	}
	udpCases := []struct{ address, port string }{
		{gateway4, strconv.Itoa(udp4.LocalAddr().(*net.UDPAddr).Port)},
		{"[" + gateway6 + "]", strconv.Itoa(udp6.LocalAddr().(*net.UDPAddr).Port)},
	}
	unknownSuffix := random()
	unknownNetwork := "aeris-guard-unknown-" + unknownSuffix
	must("docker", "network", "create", "--opt", "com.docker.network.bridge.name=aeris"+unknownSuffix, unknownNetwork)
	cleanup("docker", "network", "rm", unknownNetwork)
	if err := probeNetwork("runc", unknownNetwork, "1.1.1.1", "443"); err != nil {
		t.Fatalf("unregistered bridge lacks public connectivity before policy: %v", err)
	}
	cases := []struct {
		address, port string
		host          bool
		protected     bool
	}{
		{gateway4, port4, true, false}, {"[" + gateway6 + "]", port6, true, false},
		{"169.254.169.254", port4, true, false}, {"[fd00:ec2::254]", port6, true, false},
		{"8.44.112.1", port4, true, false}, {"[2001:4860:beef:1::1]", port6, true, false},
		{server4, servicePort, false, false}, {"[" + server6 + "]", servicePort, false, false},
		{peer4, servicePort, false, true}, {"[" + peer6 + "]", servicePort, false, true},
	}
	for _, runtime := range []string{"runc", "runsc"} {
		for _, test := range cases {
			if err := probe(runtime, test.address, test.port); err != nil {
				t.Fatalf("%s baseline to %s:%s failed: %v", runtime, test.address, test.port, err)
			}
			checkIngress()
		}
		for _, address := range []string{"1.1.1.1", "[2606:4700:4700::1111]"} {
			if err := probe(runtime, address, "443"); err != nil {
				t.Fatalf("%s cannot reach public HTTPS at %s before policy: %v", runtime, address, err)
			}
			for _, test := range udpCases {
				if err := probeUDP(runtime, test.address, test.port); err != nil {
					t.Fatalf("%s cannot reach host UDP %s before policy: %v", runtime, test.address, err)
				}
			}
		}
	}
	held := "aeris-guard-held-" + suffix
	holdCode := `$sockets=[];foreach([[$argv[1],$argv[2]],[$argv[3],$argv[4]]] as [$host,$port]){$s=stream_socket_client("tcp://".$host.":".$port,$n,$e,3);if(!$s)exit(2);stream_set_timeout($s,3);fwrite($s,"before");if(fread($s,6)!=="before")exit(3);$sockets[]=$s;}echo "ready\n";fflush(STDOUT);$end=microtime(true)+30;while(!file_exists("/tmp/continue")&&microtime(true)<$end)usleep(100000);if(!file_exists("/tmp/continue"))exit(4);foreach($sockets as $s){fwrite($s,"after");if(fread($s,5)==="after")exit(1);}echo "established traffic denied\n";`
	must("docker", "run", "-d", "--name", held, "--network", network, "--entrypoint", "php",
		image, "-r", holdCode, gateway4, port4, "["+gateway6+"]", port6)
	cleanup("docker", "rm", "-f", held)
	ready := false
	for i := 0; i < 50; i++ {
		output, err := run("docker", "logs", held)
		if err != nil {
			t.Fatalf("inspect established-flow probe: %v: %s", err, output)
		}
		if strings.Contains(string(output), "ready") {
			ready = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		t.Fatal("established-flow probe did not become ready")
	}
	config := Config{Bridges: []string{bridge}, Uplinks: []string{"eth0", peerBridge},
		ProtectedSubnets: []netip.Prefix{netip.MustParsePrefix(peerSubnet4), netip.MustParsePrefix(peerSubnet6)}}
	script, err := transaction(config, false)
	if err != nil {
		t.Fatal(err)
	}
	script = strings.ReplaceAll(script, "aeris_isolation", table)
	cmd := exec.CommandContext(ctx, "nft", "-f", "-")
	cmd.Stdin = strings.NewReader(script)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("apply disposable firewall: %v: %s", err, output)
	}
	cleanup("nft", "delete", "table", "inet", table)
	cmd = exec.CommandContext(ctx, "nft", "-f", "-")
	cmd.Stdin = strings.NewReader(script + "delete table inet " + table + "_missing\n")
	if output, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("invalid firewall replacement was accepted: %s", output)
	}
	checkIngress()
	must("docker", "exec", held, "touch", "/tmp/continue")
	if status := must("docker", "wait", held); status != "0" {
		logs, _ := run("docker", "logs", held)
		t.Fatalf("established host connections remained usable or probe failed: %s %s", status, logs)
	}
	if err := probeNetwork("runc", unknownNetwork, "1.1.1.1", "443"); err == nil {
		t.Error("unregistered bridge retained public connectivity")
	}
	for _, runtime := range []string{"runc", "runsc"} {
		for _, test := range cases {
			err := probe(runtime, test.address, test.port)
			if (test.host || test.protected) && err == nil {
				t.Errorf("%s reached protected destination %s:%s", runtime, test.address, test.port)
			}
			if !test.host && !test.protected && err != nil {
				t.Errorf("%s could not reach its own service %s:%s: %v", runtime, test.address, test.port, err)
			}
		}
		for _, address := range []string{"1.1.1.1", "[2606:4700:4700::1111]"} {
			if err := probe(runtime, address, "443"); err != nil {
				t.Errorf("%s cannot reach public HTTPS at %s with the policy: %v", runtime, address, err)
			}
			for _, test := range udpCases {
				if err := probeUDP(runtime, test.address, test.port); err == nil {
					t.Errorf("%s reached host UDP %s with the policy", runtime, test.address)
				}
			}
		}
	}
	config.ProtectedSubnets = nil
	unguarded, err := Transaction(config)
	if err != nil {
		t.Fatal(err)
	}
	cmd = exec.CommandContext(ctx, "nft", "-f", "-")
	cmd.Stdin = strings.NewReader(strings.ReplaceAll(unguarded, "aeris_isolation", table))
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("replace disposable firewall: %v: %s", err, output)
	}
	for _, test := range cases {
		if test.protected {
			if err := probe("runc", test.address, test.port); err != nil {
				policy, _ := run("nft", "list", "table", "inet", table)
				t.Errorf("publicly addressed test destination %s did not become reachable when removed from the protected list: %v\n%s", test.address, err, policy)
			}
		}
	}
	config.Uplinks = []string{"eth0"}
	isolated, err := Transaction(config)
	if err != nil {
		t.Fatal(err)
	}
	cmd = exec.CommandContext(ctx, "nft", "-f", "-")
	cmd.Stdin = strings.NewReader(strings.ReplaceAll(isolated, "aeris_isolation", table))
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("replace disposable firewall with isolated peer policy: %v: %s", err, output)
	}
	for _, runtime := range []string{"runc", "runsc"} {
		for _, test := range cases {
			if test.protected && probe(runtime, test.address, test.port) == nil {
				t.Errorf("%s reached another bridge at %s", runtime, test.address)
			}
		}
	}
}
