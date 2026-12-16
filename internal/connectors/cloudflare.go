package connectors

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var (
	ErrInvalid  = errors.New("invalid connector configuration")
	ErrConflict = errors.New("another managed tunnel is configured")
	tunnelID    = regexp.MustCompile(`^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$`)
)

type Status struct {
	Available bool   `json:"available"`
	Running   bool   `json:"running"`
	Enabled   bool   `json:"enabled"`
	TunnelID  string `json:"tunnel_id,omitempty"`
	Error     string `json:"error,omitempty"`
}

type configuration struct {
	TunnelID string `json:"tunnel_id"`
	Enabled  bool   `json:"enabled"`
}

// Manager owns only the cloudflared child it starts; no system process discovery is used.
type Manager struct {
	mu     sync.Mutex
	ctx    context.Context
	root   string
	config configuration
	cmd    *exec.Cmd
	cancel context.CancelFunc
	done   chan struct{}
	err    string
}

func New(ctx context.Context, root string) (*Manager, error) {
	m := &Manager{ctx: ctx, root: root}
	data, err := os.ReadFile(m.path("connector.json"))
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read managed connector configuration: %w", err)
	}
	if json.Unmarshal(data, &m.config) != nil || !tunnelID.MatchString(m.config.TunnelID) {
		return nil, errors.New("invalid saved managed connector configuration")
	}
	if m.config.Enabled {
		if err := m.startLocked(); err != nil {
			m.err = "The saved managed connector could not start; inspect its private log and retry."
			slog.Error(m.err, "error", err)
		}
	}
	return m, nil
}

// Available reports whether cloudflared can be executed by the worker service.
func Available() bool {
	path, err := exec.LookPath("cloudflared")
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	return cmd.Run() == nil
}

func (m *Manager) Status() Status {
	available := Available()
	m.mu.Lock()
	defer m.mu.Unlock()
	running := m.cmd != nil
	if running {
		select {
		case <-m.done:
			running = false
		default:
		}
	}
	return Status{Available: available, Running: running, Enabled: m.config.Enabled, TunnelID: m.config.TunnelID, Error: m.err}
}

func (m *Manager) Configure(id, token string) (Status, error) {
	if !validToken(id, token) {
		return Status{}, ErrInvalid
	}
	if !Available() {
		return Status{}, errors.New("install a working cloudflared executable on the native worker before deploying a connector")
	}
	m.mu.Lock()
	if m.config.Enabled && m.config.TunnelID != id {
		m.mu.Unlock()
		return Status{}, ErrConflict
	}
	if m.config.Enabled && m.config.TunnelID == id && m.cmd != nil {
		select {
		case <-m.done:
		default:
			savedToken, err := os.ReadFile(m.path("token"))
			if err != nil {
				m.mu.Unlock()
				return Status{}, fmt.Errorf("read managed connector credential: %w", err)
			}
			if bytes.Equal(savedToken, []byte(token)) {
				m.mu.Unlock()
				return m.Status(), nil
			}
		}
	}
	if err := m.stopLocked(); err != nil {
		m.mu.Unlock()
		return Status{}, err
	}
	if err := m.writePrivate("token", []byte(token)); err != nil {
		m.mu.Unlock()
		return Status{}, err
	}
	m.config = configuration{TunnelID: id, Enabled: true}
	if err := m.saveLocked(); err != nil {
		m.mu.Unlock()
		return Status{}, err
	}
	err := m.startLocked()
	if err != nil {
		m.err = "Managed connector startup failed; inspect its private log."
	}
	m.mu.Unlock()
	if err != nil {
		return Status{}, err
	}
	return m.Status(), nil
}

func (m *Manager) Stop(id string) (Status, error) {
	m.mu.Lock()
	if !tunnelID.MatchString(id) || (m.config.TunnelID != "" && m.config.TunnelID != id) {
		m.mu.Unlock()
		return Status{}, ErrConflict
	}
	m.config = configuration{TunnelID: id, Enabled: false}
	if err := m.saveLocked(); err != nil {
		m.mu.Unlock()
		return Status{}, err
	}
	err := m.stopLocked()
	if err == nil {
		m.err = ""
	}
	m.mu.Unlock()
	if err != nil {
		return Status{}, err
	}
	return m.Status(), nil
}

// Forget removes a disabled connector configuration after its tunnel has been deleted.
func (m *Manager) Forget(id string) (Status, error) {
	m.mu.Lock()
	if !tunnelID.MatchString(id) || m.config.Enabled || (m.config.TunnelID != "" && m.config.TunnelID != id) || m.cmd != nil {
		m.mu.Unlock()
		return Status{}, ErrConflict
	}
	for _, path := range []string{m.path("connector.json"), m.path("token")} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			m.mu.Unlock()
			return Status{}, fmt.Errorf("remove disabled connector configuration: %w", err)
		}
	}
	m.config = configuration{}
	m.err = ""
	m.mu.Unlock()
	return m.Status(), nil
}

// Close stops the owned child but retains desired configuration for the next worker start.
func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopLocked()
}

func (m *Manager) startLocked() error {
	token, err := os.ReadFile(m.path("token"))
	if err != nil || !validToken(m.config.TunnelID, string(token)) {
		return errors.New("managed connector credential is missing or does not match its tunnel")
	}
	log, err := os.OpenFile(m.path("connector.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("open private connector log: %w", err)
	}
	ctx, cancel := context.WithCancel(m.ctx)
	cmd := exec.CommandContext(ctx, "cloudflared", "tunnel", "--config", os.DevNull, "--no-autoupdate", "--loglevel", "warn", "run", "--token-file", m.path("token"))
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "TUNNEL_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		cancel()
		log.Close()
		return fmt.Errorf("start managed connector: %w", err)
	}
	done := make(chan struct{})
	m.cmd, m.cancel, m.done, m.err = cmd, cancel, done, ""
	go func() {
		err := cmd.Wait()
		log.Close()
		close(done)
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.cmd == cmd {
			m.cmd = nil
			if ctx.Err() == nil {
				m.err = "Managed connector exited unexpectedly; inspect its private log and restart it."
				slog.Error(m.err, "exit_error", err)
			}
		}
	}()
	select {
	case <-done:
		m.cmd = nil
		cancel()
		return errors.New("managed connector exited during startup; inspect its private log")
	case <-time.After(300 * time.Millisecond):
		return nil
	}
}

func (m *Manager) stopLocked() error {
	if m.cmd == nil {
		return nil
	}
	m.cancel()
	select {
	case <-m.done:
		m.cmd = nil
		m.cancel = nil
		return nil
	case <-time.After(5 * time.Second):
		return errors.New("managed connector termination was not confirmed")
	}
}

func (m *Manager) path(name string) string {
	return filepath.Join(m.root, ".cloudflare-"+name)
}

func (m *Manager) saveLocked() error {
	data, err := json.Marshal(m.config)
	if err != nil {
		return err
	}
	return m.writePrivate("connector.json", data)
}

func (m *Manager) writePrivate(name string, data []byte) error {
	file, err := os.CreateTemp(m.root, ".cloudflare-write-")
	if err != nil {
		return fmt.Errorf("create private connector file: %w", err)
	}
	path := file.Name()
	defer os.Remove(path)
	if _, err := file.Write(data); err != nil {
		file.Close()
		return fmt.Errorf("write private connector file: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close private connector file: %w", err)
	}
	if err := os.Rename(path, m.path(name)); err != nil {
		return fmt.Errorf("replace private connector file: %w", err)
	}
	return nil
}

func validToken(id, token string) bool {
	if !tunnelID.MatchString(id) || len(token) < 20 || len(token) > 16384 || strings.ContainsAny(token, " \t\r\n") {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(token)
	}
	var value struct {
		Account string `json:"a"`
		Tunnel  string `json:"t"`
		Secret  string `json:"s"`
	}
	return err == nil && json.Unmarshal(raw, &value) == nil && value.Tunnel == id && value.Account != "" && value.Secret != ""
}
