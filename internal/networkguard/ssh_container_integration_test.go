package networkguard

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSSHIngressContainerFiltersAssignedPortsAndReconciles(t *testing.T) {
	if os.Getenv("AERIS_TEST_SSH_FIREWALL_CONTAINER") != "1" {
		t.Skip("set AERIS_TEST_SSH_FIREWALL_CONTAINER=1 with the isolated nftables fixture image")
	}
	name := fmt.Sprintf("aeris-ssh-firewall-%d", time.Now().UnixNano())
	program := `import socket, threading, time
def listen(port):
    server = socket.socket()
    server.bind(("0.0.0.0", port))
    server.listen()
    while True:
        client, _ = server.accept()
        client.sendall(b"SSH ingress fixture\n")
        client.close()
for port in (52001, 52002):
    threading.Thread(target=listen, args=(port,), daemon=True).start()
print("fixture ready", flush=True)
time.sleep(120)
`
	command := exec.Command("docker", "run", "--detach", "--name", name, "--cap-add", "NET_ADMIN", "--memory=256m",
		"-p", "127.0.0.1::52001", "-p", "127.0.0.1::52002", "aeris-ssh-firewall-test:local", "python3", "-u", "-c", program)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("start isolated firewall fixture: %v %s", err, output)
	}
	t.Cleanup(func() {
		if output, err := exec.Command("docker", "rm", "-f", name).CombinedOutput(); err != nil {
			t.Errorf("remove isolated firewall fixture: %v %s", err, output)
		}
	})
	output, err := exec.Command("docker", "inspect", "--format", "{{json .NetworkSettings.Ports}}", name).Output()
	if err != nil {
		t.Fatal(err)
	}
	var ports map[string][]struct{ HostPort string }
	if err := json.Unmarshal(output, &ports); err != nil {
		t.Fatal(err)
	}
	if len(ports["52001/tcp"]) != 1 || len(ports["52002/tcp"]) != 1 {
		t.Fatalf("fixture ports were not published: %s", output)
	}
	blocked := net.JoinHostPort("127.0.0.1", ports["52001/tcp"][0].HostPort)
	allowed := net.JoinHostPort("127.0.0.1", ports["52002/tcp"][0].HostPort)
	connects := func(address string) bool {
		connection, err := net.DialTimeout("tcp", address, time.Second)
		if err != nil {
			return false
		}
		defer connection.Close()
		_ = connection.SetReadDeadline(time.Now().Add(time.Second))
		buffer := make([]byte, 64)
		count, err := connection.Read(buffer)
		return err == nil && strings.HasPrefix(string(buffer[:count]), "SSH ingress fixture")
	}
	ready := false
	for i := 0; i < 50; i++ {
		if connects(allowed) && connects(blocked) {
			ready = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		t.Fatal("fixture listeners did not become ready")
	}
	peer := name + "-peer"
	peerProgram := `import socket
server = socket.socket()
server.bind(("0.0.0.0", 9000))
server.listen()
while True:
    client, _ = server.accept()
    client.sendall(b"SSH outbound reply fixture")
    client.close()
`
	if output, err := exec.Command("docker", "run", "--detach", "--name", peer, "--memory=128m",
		"aeris-ssh-firewall-test:local", "python3", "-u", "-c", peerProgram).CombinedOutput(); err != nil {
		t.Fatalf("start outbound connection peer: %v %s", err, output)
	}
	t.Cleanup(func() {
		if output, err := exec.Command("docker", "rm", "-f", peer).CombinedOutput(); err != nil {
			t.Errorf("remove outbound connection peer: %v %s", err, output)
		}
	})
	peerAddress, err := exec.Command("docker", "inspect", "--format",
		"{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", peer).Output()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := netip.ParseAddr(strings.TrimSpace(string(peerAddress))); err != nil {
		t.Fatalf("invalid fixture peer address: %v", err)
	}
	outbound := func(port string) bool {
		client := `import socket, sys
connection = socket.socket()
connection.settimeout(2)
connection.bind(("0.0.0.0", int(sys.argv[2])))
connection.connect((sys.argv[1], 9000))
assert connection.recv(64) == b"SSH outbound reply fixture"
connection.close()
`
		_, err := exec.Command("docker", "exec", name, "python3", "-c", client,
			strings.TrimSpace(string(peerAddress)), port).CombinedOutput()
		return err == nil
	}
	ready = false
	for i := 0; i < 50; i++ {
		if outbound("51999") {
			ready = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		t.Fatal("outbound fixture peer did not become ready")
	}
	config := SSHIngress{Table: "aeris_ssh_0123456789ab", BindAddress: netip.MustParseAddr("0.0.0.0"),
		PortStart: 52000, PortEnd: 52004, AllowedPorts: []int{52002}}
	bin := t.TempDir()
	// Run the production nft backend only inside the disposable network namespace.
	if err := os.WriteFile(filepath.Join(bin, "nft"), []byte("#!/bin/sh\nexec docker exec -i \"$AERIS_TEST_NFT_CONTAINER\" nft \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AERIS_TEST_NFT_CONTAINER", name)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := ApplySSHIngress(ctx, config); err != nil {
		t.Fatal(err)
	}
	if !connects(allowed) || connects(blocked) {
		t.Fatal("Linux ingress did not distinguish assigned and unassigned ports")
	}
	if !outbound("52000") {
		t.Fatal("SSH ingress blocked replies to a worker-initiated connection using a reserved source port")
	}
	other := config
	other.Table = "aeris_ssh_1123456789ab"
	if err := ApplySSHIngress(ctx, other); err == nil || !strings.Contains(err.Error(), "overlaps") {
		t.Fatalf("overlapping worker ingress was accepted: %v", err)
	}
	other.PortStart, other.PortEnd, other.AllowedPorts = 52005, 52006, nil
	if err := ApplySSHIngress(ctx, other); err != nil {
		t.Fatalf("independent worker range was rejected: %v", err)
	}
	config.AllowedPorts = nil
	if err := ApplySSHIngress(ctx, config); err != nil {
		t.Fatal(err)
	}
	if connects(allowed) {
		t.Fatal("reconciliation retained revoked port access")
	}
	if !outbound("52004") {
		t.Fatal("revocation blocked replies to an outbound connection")
	}
}
