package sites

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"
)

type SSHRequest struct {
	PublicKeys []string `json:"public_keys"`
	Port       int      `json:"port,omitempty"`
}

type SSHStatus struct {
	Enabled      bool     `json:"enabled"`
	Port         int      `json:"port"`
	Username     string   `json:"username"`
	Path         string   `json:"path"`
	HostKey      string   `json:"host_key"`
	Fingerprints []string `json:"fingerprints"`
}

type sshRecord struct {
	State         string   `json:"state,omitempty"`
	Port          int      `json:"port,omitempty"`
	PreviousPort  int      `json:"previous_port,omitempty"`
	HostKey       string   `json:"host_key,omitempty"`
	Fingerprints  []string `json:"fingerprints,omitempty"`
	AutomationKey string   `json:"automation_public_key,omitempty"`
}

type AutomationSSHRequest struct {
	PublicKey string `json:"public_key"`
	Enable    bool   `json:"enable"`
}

type AutomationSSHStatus struct {
	SSHStatus
	AutomationFingerprint string `json:"automation_fingerprint"`
}

func (m *Manager) AutomationSSHStatus(slug string) (AutomationSSHStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return AutomationSSHStatus{}, err
	}
	return m.automationSSHStatusLocked(rec)
}

func (m *Manager) automationSSHStatusLocked(rec record) (AutomationSSHStatus, error) {
	status, err := m.sshStatusLocked(rec)
	result := AutomationSSHStatus{SSHStatus: status}
	if rec.SSH.AutomationKey != "" {
		_, fps, parseErr := validateSSHKeys([]string{rec.SSH.AutomationKey})
		if parseErr != nil {
			return result, parseErr
		}
		result.AutomationFingerprint = fps[0]
	}
	return result, err
}

func (m *Manager) ConfigureAutomationSSH(slug string, req AutomationSSHRequest) (AutomationSSHStatus, error) {
	key, _, err := validateSSHKeys([]string{req.PublicKey})
	if err != nil {
		return AutomationSSHStatus{}, err
	}
	parsed, _, _, _, _ := ssh.ParseAuthorizedKey(key)
	if parsed.Type() != ssh.KeyAlgoED25519 {
		return AutomationSSHStatus{}, fmt.Errorf("%w: automation key must be Ed25519", ErrInvalid)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return AutomationSSHStatus{}, err
	}
	if err := m.syncConflictLocked(rec); err != nil {
		return AutomationSSHStatus{}, err
	}
	if rec.Status != "ready" && req.Enable {
		return AutomationSSHStatus{}, fmt.Errorf("%w: site must be ready to enable SSH", ErrConflict)
	}
	if rec.Status != "ready" && rec.Status != "stopped" && rec.Status != "removed" {
		return AutomationSSHStatus{}, fmt.Errorf("%w: site is not available for key rotation", ErrConflict)
	}
	if rec.SSH.State != "" && rec.SSH.State != "disabled" && rec.SSH.State != "enabled" {
		return AutomationSSHStatus{}, fmt.Errorf("%w: resolve interrupted SSH configuration first", ErrConflict)
	}
	if req.Enable || (rec.SSH.State == "enabled" && rec.Status == "ready") {
		if err := m.assertReservationsWithinBudget(); err != nil {
			return AutomationSSHStatus{}, err
		}
	}
	rec.SSH.AutomationKey = strings.TrimSpace(string(key))
	if err := m.writeRecord(rec); err != nil {
		return AutomationSSHStatus{}, err
	}
	if req.Enable || (rec.SSH.State == "enabled" && rec.Status == "ready") {
		keys, fps, err := m.userSSHKeys(rec)
		if err != nil {
			return AutomationSSHStatus{}, err
		}
		if _, err := m.configureSSHLocked(rec, SSHRequest{Port: rec.SSH.Port}, keys, fps); err != nil {
			return AutomationSSHStatus{}, err
		}
		rec, err = m.readRecord(slug)
		if err != nil {
			return AutomationSSHStatus{}, err
		}
	} else if rec.SSH.State == "enabled" {
		keys, fps, err := m.userSSHKeys(rec)
		if err == nil {
			keys, fps, err = m.authorizedSSHKeys(rec, keys, fps)
		}
		if err == nil {
			err = writePrivateFile(filepath.Join(m.root, slug, "ssh", "authorized_keys"), keys)
		}
		if err != nil {
			return AutomationSSHStatus{}, err
		}
		rec.SSH.Fingerprints = fps
		if err := m.writeRecord(rec); err != nil {
			return AutomationSSHStatus{}, err
		}
	}
	return m.automationSSHStatusLocked(rec)
}

func (m *Manager) userSSHKeys(rec record) ([]byte, []string, error) {
	data, err := os.ReadFile(filepath.Join(m.root, rec.Slug, "ssh", "user_keys"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil, nil
	}
	return validateSSHKeys(strings.Split(strings.TrimSpace(string(data)), "\n"))
}

func (m *Manager) authorizedSSHKeys(rec record, keys []byte, fingerprints []string) ([]byte, []string, error) {
	managed, err := os.ReadFile(filepath.Join(m.root, rec.Slug, "ssh", "managed_key"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	additional := []string{strings.TrimSpace(string(managed)), rec.SSH.AutomationKey}
	if rec.Environment == "development" && (rec.Editor.State == "ready" || rec.Editor.State == "starting") {
		additional = append(additional, rec.Editor.PublicKeys...)
	}
	for _, line := range additional {
		if line == "" {
			continue
		}
		data, fps, err := validateSSHKeys([]string{line})
		if err != nil {
			return nil, nil, err
		}
		found := false
		for _, fp := range fingerprints {
			found = found || fp == fps[0]
		}
		if !found {
			keys = append(keys, data...)
			fingerprints = append(fingerprints, fps[0])
		}
	}
	return keys, fingerprints, nil
}

func validateSSHKeys(keys []string) ([]byte, []string, error) {
	if len(keys) == 0 || len(keys) > 32 {
		return nil, nil, fmt.Errorf("%w: provide 1–32 public keys", ErrInvalid)
	}
	var result bytes.Buffer
	fingerprints := make([]string, 0, len(keys))
	seen := map[string]bool{}
	for _, line := range keys {
		if len(line) > 8192 || strings.ContainsAny(line, "\r\n\x00") {
			return nil, nil, fmt.Errorf("%w: invalid public key", ErrInvalid)
		}
		key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(line))
		if err != nil || len(options) != 0 || len(bytes.TrimSpace(rest)) != 0 {
			return nil, nil, fmt.Errorf("%w: invalid public key or authorized-key options", ErrInvalid)
		}
		switch key.Type() {
		case ssh.KeyAlgoED25519, ssh.KeyAlgoRSA, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521:
		default:
			return nil, nil, fmt.Errorf("%w: unsupported public key type", ErrInvalid)
		}
		if key.Type() == ssh.KeyAlgoRSA {
			cryptoKey, ok := key.(ssh.CryptoPublicKey)
			if !ok {
				return nil, nil, fmt.Errorf("%w: invalid RSA key", ErrInvalid)
			}
			if rsaKey, ok := cryptoKey.CryptoPublicKey().(*rsa.PublicKey); !ok || rsaKey.N.BitLen() < 2048 {
				return nil, nil, fmt.Errorf("%w: RSA keys must be at least 2048 bits", ErrInvalid)
			}
		}
		fingerprint := ssh.FingerprintSHA256(key)
		if seen[fingerprint] {
			return nil, nil, fmt.Errorf("%w: duplicate public key", ErrInvalid)
		}
		seen[fingerprint] = true
		fingerprints = append(fingerprints, fingerprint)
		result.Write(ssh.MarshalAuthorizedKey(key))
	}
	return result.Bytes(), fingerprints, nil
}

func (m *Manager) reservedPorts(sites []Site) ([]Site, error) {
	reserved := append([]Site(nil), sites...)
	for _, site := range sites {
		rec, err := m.readRecord(site.Slug)
		if err != nil {
			return nil, err
		}
		if rec.SSH.Port != 0 && rec.SSH.State != "" && rec.SSH.State != "disabled" {
			reserved = append(reserved, Site{Slug: site.Slug, Port: rec.SSH.Port})
		}
		if rec.SSH.PreviousPort != 0 && rec.SSH.State != "disabled" {
			reserved = append(reserved, Site{Slug: site.Slug, Port: rec.SSH.PreviousPort})
		}
		if rec.Editor.Port != 0 && editorOpen(rec) {
			reserved = append(reserved, Site{Slug: site.Slug, Port: rec.Editor.Port})
		}
	}
	return reserved, nil
}

func (m *Manager) SSHStatus(slug string) (SSHStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return SSHStatus{}, err
	}
	return m.sshStatusLocked(rec)
}

func (m *Manager) sshStatusLocked(rec record) (SSHStatus, error) {
	return m.sshStatusContextLocked(m.ctx, rec)
}

func (m *Manager) sshStatusContextLocked(ctx context.Context, rec record) (SSHStatus, error) {
	status := SSHStatus{Port: rec.SSH.Port, Username: "www-data", Path: "/var/www/html/public", HostKey: rec.SSH.HostKey, Fingerprints: append([]string{}, rec.SSH.Fingerprints...)}
	switch rec.SSH.State {
	case "", "disabled":
		return status, nil
	case "enabled":
		if rec.Status == "stopped" || rec.Status == "removed" {
			return status, nil
		}
		if rec.Status != "ready" {
			return SSHStatus{}, fmt.Errorf("%w: site is not ready; SSH state is uncertain", ErrConflict)
		}
		running, err := m.sshRunningContext(ctx, rec)
		if err != nil {
			return SSHStatus{}, err
		}
		if !running {
			return SSHStatus{}, errors.New("SSH sidecar is not running; disable or reconfigure SSH")
		}
		status.Enabled = true
		return status, nil
	default:
		return SSHStatus{}, fmt.Errorf("%w: SSH operation was interrupted or failed; disable or reconfigure SSH", ErrConflict)
	}
}

func (m *Manager) ConfigureSSH(slug string, req SSHRequest) (SSHStatus, error) {
	keys, fingerprints, err := validateSSHKeys(req.PublicKeys)
	if err != nil {
		return SSHStatus{}, err
	}
	if req.Port < 0 || (req.Port != 0 && (req.Port < 1024 || req.Port > 65535)) {
		return SSHStatus{}, fmt.Errorf("%w: SSH port must be between 1024 and 65535, or zero", ErrInvalid)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return SSHStatus{}, err
	}
	if err := m.syncConflictLocked(rec); err != nil {
		return SSHStatus{}, err
	}
	if rec.Status != "ready" {
		return SSHStatus{}, fmt.Errorf("%w: site must be ready", ErrConflict)
	}
	return m.configureSSHLocked(rec, req, keys, fingerprints)
}

func (m *Manager) configureSSHLocked(rec record, req SSHRequest, keys []byte, fingerprints []string) (SSHStatus, error) {
	return m.configureSSHContextLocked(m.ctx, rec, req, keys, fingerprints)
}

func (m *Manager) configureSSHContextLocked(ctx context.Context, rec record, req SSHRequest, keys []byte, fingerprints []string) (SSHStatus, error) {
	if err := m.assertReservationsWithinBudget(); err != nil {
		return SSHStatus{}, err
	}
	slug := rec.Slug
	existing, err := m.listLocked()
	if err != nil {
		return SSHStatus{}, err
	}
	reserved, err := m.reservedPorts(existing)
	if err != nil {
		return SSHStatus{}, err
	}
	if req.Port == 0 {
		req.Port, err = chooseSSHPort(reserved, m.sshBind)
		if err != nil {
			return SSHStatus{}, err
		}
	} else {
		for _, site := range reserved {
			if site.Port == req.Port && !(site.Slug == slug && rec.SSH.Port == req.Port && rec.Port != req.Port) {
				return SSHStatus{}, fmt.Errorf("%w: port is already assigned to %s", ErrExists, site.Slug)
			}
		}
	}
	if req.Port != rec.SSH.Port || rec.SSH.State == "" || rec.SSH.State == "disabled" {
		listener, err := net.Listen("tcp", net.JoinHostPort(m.sshBind, strconv.Itoa(req.Port)))
		if err != nil {
			return SSHStatus{}, fmt.Errorf("%w: SSH port is unavailable", ErrInvalid)
		}
		if err := listener.Close(); err != nil {
			return SSHStatus{}, fmt.Errorf("release SSH port check: %w", err)
		}
	}
	hostKey, err := m.ensureHostKey(rec)
	if err != nil {
		return SSHStatus{}, err
	}
	oldPort := rec.SSH.Port
	if oldPort == req.Port {
		oldPort = 0
	}
	rec.SSH = sshRecord{State: "updating", Port: req.Port, PreviousPort: oldPort, HostKey: hostKey, Fingerprints: fingerprints, AutomationKey: rec.SSH.AutomationKey}
	if err := m.writeRecord(rec); err != nil {
		return SSHStatus{}, err
	}
	// Stop the old listener before replacing the key file, ending old sessions.
	if err := m.runSSHContext(ctx, rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard); err != nil {
		return SSHStatus{}, fmt.Errorf("stop existing SSH sidecar: %w", err)
	}
	rec.SSH.PreviousPort = 0
	if err := m.writeRecord(rec); err != nil {
		return SSHStatus{}, err
	}
	if err := writePrivateFile(filepath.Join(m.root, slug, "ssh", "authorized_keys"), keys); err != nil {
		return SSHStatus{}, err
	}
	if err := writePrivateFile(filepath.Join(m.root, slug, "ssh", "user_keys"), keys); err != nil {
		return SSHStatus{}, err
	}
	keys, rec.SSH.Fingerprints, err = m.authorizedSSHKeys(rec, keys, fingerprints)
	if err != nil {
		return SSHStatus{}, err
	}
	if err := writePrivateFile(filepath.Join(m.root, slug, "ssh", "authorized_keys"), keys); err != nil {
		return SSHStatus{}, err
	}
	if err := m.startSSHContext(ctx, rec); err != nil {
		cleanup := m.runSSHContext(ctx, rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard)
		return SSHStatus{}, errors.Join(fmt.Errorf("start SSH sidecar: %w", err), cleanup)
	}
	rec.SSH.State = "enabled"
	if err := m.writeRecord(rec); err != nil {
		cleanup := m.runSSHContext(ctx, rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard)
		return SSHStatus{}, errors.Join(err, cleanup)
	}
	return m.sshStatusContextLocked(ctx, rec)
}

func (m *Manager) DisableSSH(slug string) (SSHStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return SSHStatus{}, err
	}
	if err := m.syncConflictLocked(rec); err != nil {
		return SSHStatus{}, err
	}
	return m.disableSSHLocked(rec, m.ctx)
}

func (m *Manager) disableSSHLocked(rec record, ctx context.Context) (SSHStatus, error) {
	slug := rec.Slug
	if rec.SSH.State == "" || rec.SSH.State == "disabled" {
		return m.sshStatusLocked(rec)
	}
	rec.SSH.State = "disabling"
	if err := m.writeRecord(rec); err != nil {
		return SSHStatus{}, err
	}
	if err := m.runSSHContext(ctx, rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard); err != nil {
		return SSHStatus{}, fmt.Errorf("disable SSH sidecar: %w", err)
	}
	for _, name := range []string{"authorized_keys"} {
		if err := os.Remove(filepath.Join(m.root, slug, "ssh", name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return SSHStatus{}, fmt.Errorf("remove authorized keys: %w", err)
		}
	}
	rec.SSH.State = "disabled"
	rec.SSH.Port = 0
	rec.SSH.PreviousPort = 0
	rec.SSH.Fingerprints = nil
	if err := m.writeRecord(rec); err != nil {
		return SSHStatus{}, err
	}
	return m.sshStatusLocked(rec)
}

func chooseSSHPort(reserved []Site, bind string) (int, error) {
	used := map[int]bool{}
	for _, site := range reserved {
		used[site.Port] = true
	}
	for i := 0; i < 100; i++ {
		listener, err := net.Listen("tcp", net.JoinHostPort(bind, "0"))
		if err != nil {
			return 0, fmt.Errorf("allocate SSH port: %w", err)
		}
		port := listener.Addr().(*net.TCPAddr).Port
		if err := listener.Close(); err != nil {
			return 0, err
		}
		if port >= 1024 && !used[port] {
			return port, nil
		}
	}
	return 0, errors.New("could not select an unassigned SSH port")
}

func (m *Manager) ensureHostKey(rec record) (string, error) {
	dir := filepath.Join(m.root, rec.Slug, "ssh")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fmt.Errorf("create SSH directory: %w", err)
	}
	path := filepath.Join(dir, "host_ed25519_key")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		_, private, genErr := ed25519.GenerateKey(rand.Reader)
		if genErr != nil {
			return "", fmt.Errorf("generate SSH host key: %w", genErr)
		}
		block, genErr := ssh.MarshalPrivateKey(private, "")
		if genErr != nil {
			return "", fmt.Errorf("encode SSH host key: %w", genErr)
		}
		data = pem.EncodeToMemory(block)
		if err := writePrivateFile(path, data); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", fmt.Errorf("read SSH host key: %w", err)
	}
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil || signer.PublicKey().Type() != ssh.KeyAlgoED25519 {
		return "", errors.New("invalid SSH host key")
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))), nil
}

func writePrivateFile(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".ssh-*")
	if err != nil {
		return fmt.Errorf("create private SSH file: %w", err)
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write private SSH file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close private SSH file: %w", err)
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return fmt.Errorf("save private SSH file: %w", err)
	}
	return nil
}

func (m *Manager) runSSH(rec record, operation []string, output io.Writer) error {
	return m.runSSHContext(m.ctx, rec, operation, output)
}

func (m *Manager) runSSHContext(ctx context.Context, rec record, operation []string, output io.Writer) error {
	args := []string{"compose", "-p", rec.Project, "-f", filepath.Join(m.runtimeTemplates(rec), "compose.yaml"), "-f", filepath.Join(m.runtimeTemplates(rec), "compose.ssh.yaml")}
	if rec.SyncNetwork != "" {
		args = append(args, "-f", filepath.Join(m.runtimeTemplates(rec), "compose.ssh.sync.yaml"))
	}
	args = append(args, "--profile", "ssh")
	args = append(args, operation...)
	bind := m.sshBind
	if strings.Contains(bind, ":") {
		bind = "[" + bind + "]"
	}
	env := append(m.environment(rec, Request{}),
		"SSH_BIND_ADDRESS="+bind, "SSH_PORT="+strconv.Itoa(rec.SSH.Port),
		"SSH_HOST_KEY_PATH="+filepath.Join(m.root, rec.Slug, "ssh", "host_ed25519_key"),
		"SSH_AUTHORIZED_KEYS_PATH="+filepath.Join(m.root, rec.Slug, "ssh", "authorized_keys"))
	forwarding := "no"
	if rec.Environment == "development" && editorOpen(rec) {
		forwarding = "yes"
	}
	env = append(env, "SSH_EDITOR_FORWARDING="+forwarding)
	return m.runner.Run(ctx, m.engine, args, env, output)
}

func (m *Manager) sshRunning(rec record) (bool, error) {
	return m.sshRunningContext(m.ctx, rec)
}

func (m *Manager) sshRunningContext(ctx context.Context, rec record) (bool, error) {
	output := &boundedOutput{limit: 4096}
	if err := m.runSSHContext(ctx, rec, []string{"ps", "--status", "running", "--services", "ssh"}, output); err != nil {
		return false, fmt.Errorf("inspect SSH sidecar: %w", err)
	}
	return strings.TrimSpace(output.buffer.String()) == "ssh", nil
}

func (m *Manager) startSSH(rec record) error {
	return m.startSSHContext(m.ctx, rec)
}

func (m *Manager) startSSHContext(ctx context.Context, rec record) error {
	if err := m.runSSHContext(ctx, rec, []string{"up", "-d", "--build", "--no-deps", "--force-recreate", "ssh"}, io.Discard); err != nil {
		return err
	}
	output := &boundedOutput{limit: 4096}
	err := m.runSSHContext(ctx, rec, []string{"ps", "--status", "running", "--services", "ssh"}, output)
	if err != nil {
		return err
	}
	if strings.TrimSpace(output.buffer.String()) != "ssh" {
		return errors.New("SSH sidecar did not stay running")
	}
	return nil
}
