package sites

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/networkguard"
)

// SSHPolicy defines an exclusive native SSH port range and its firewall owner.
type SSHPolicy struct {
	Mode      string
	PortStart int
	PortEnd   int
}

// ValidSSHPolicy validates explicit settings without modifying host rules.
func ValidSSHPolicy(mode string, start, end int) error {
	if mode != "" && mode != "manual" && mode != "managed" {
		return errors.New("SSH firewall mode must be manual or managed")
	}
	if start == 0 {
		start = 49152
	}
	if end == 0 {
		end = 65535
	}
	if start < 1024 || end > 65535 || start > end {
		return errors.New("SSH port range must be ordered and between 1024 and 65535")
	}
	return nil
}

func configuredSSHPolicy() (SSHPolicy, error) {
	policy := SSHPolicy{Mode: os.Getenv("AERIS_SSH_FIREWALL_MODE"), PortStart: 49152, PortEnd: 65535}
	if policy.Mode == "" {
		policy.Mode = "manual"
	}
	for name, target := range map[string]*int{"AERIS_SSH_PORT_START": &policy.PortStart, "AERIS_SSH_PORT_END": &policy.PortEnd} {
		if value := os.Getenv(name); value != "" {
			number, err := strconv.Atoi(value)
			if err != nil || number == 0 {
				return SSHPolicy{}, fmt.Errorf("%s must be a nonzero integer", name)
			}
			*target = number
		}
	}
	return policy, ValidSSHPolicy(policy.Mode, policy.PortStart, policy.PortEnd)
}

func (m *Manager) sshFirewallTable() string {
	sum := sha256.Sum256([]byte(m.hostID))
	return fmt.Sprintf("aeris_ssh_%x", sum[:6])
}

func (m *Manager) initializeSSHFirewall() error {
	m.applySSHIngress = networkguard.ApplySSHIngress
	marker := filepath.Join(m.root, ".ssh-firewall-managed")
	if m.sshPolicy.Mode == "managed" {
		if runtime.GOOS != "linux" || m.engine != "docker" {
			return errors.New("managed SSH firewall requires a Linux Docker worker with nftables")
		}
		m.sshFirewallActive = true
		if err := m.reconcileSSHFirewall(m.ctx); err != nil {
			m.sshFirewallActive = false
			return err
		}
		return writePrivateFile(marker, []byte("managed\n"))
	}
	if _, err := os.Lstat(marker); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
	defer cancel()
	if err := networkguard.RemoveSSHIngress(ctx, m.sshFirewallTable()); err != nil {
		return err
	}
	return os.Remove(marker)
}

func (m *Manager) reconcileSSHFirewall(ctx context.Context) error {
	if !m.sshFirewallActive {
		return nil
	}
	list, err := m.listStartupSites()
	if err != nil {
		return err
	}
	config := networkguard.SSHIngress{Table: m.sshFirewallTable(), BindAddress: netip.MustParseAddr(m.sshBind),
		PortStart: m.sshPolicy.PortStart, PortEnd: m.sshPolicy.PortEnd}
	for _, site := range list {
		rec, err := m.lifecycleRecord(site.Slug)
		if err != nil {
			return err
		}
		if rec.DevelopmentSSH.State == "enabled" && rec.SSH.State == "enabled" {
			config.AllowedPorts = append(config.AllowedPorts, rec.SSH.Port)
		}
	}
	timeout, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return m.applySSHIngress(timeout, config)
}
