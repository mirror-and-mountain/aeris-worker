package sites

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/apps"
	"github.com/mirror-and-mountain/aeris-worker/internal/stack"
)

type developmentSSHRecord struct {
	State      string `json:"state,omitempty"`
	Generation string `json:"generation,omitempty"`
	LastPort   int    `json:"last_port,omitempty"`
}

type DevelopmentSSHStatus struct {
	SSHStatus
	// State is "enabled", "disabled" or "interrupted". Interrupted access may
	// still be reachable and must be disabled before it is enabled again.
	State              string     `json:"state"`
	Hostname           string     `json:"hostname"`
	Available          bool       `json:"available"`
	UnavailableReason  *string    `json:"unavailable_reason"`
	IdleTimeoutSeconds int        `json:"idle_timeout_seconds"`
	IdleWarningSeconds int        `json:"idle_warning_seconds"`
	IdleExpiresAt      *time.Time `json:"idle_expires_at"`
	IdleWarning        bool       `json:"idle_warning"`
	FirewallMode       string     `json:"firewall_mode"`
	PortStart          int        `json:"port_start"`
	PortEnd            int        `json:"port_end"`
}

func nativeSSHOpen(rec record) bool {
	return rec.DevelopmentSSH.State != "" && rec.DevelopmentSSH.State != "disabled"
}

// developmentSSHState summarizes native SSH for callers that must not treat
// interrupted access as either usable or closed.
func developmentSSHState(rec record) string {
	switch {
	case !nativeSSHOpen(rec):
		return "disabled"
	case rec.DevelopmentSSH.State == "enabled":
		return "enabled"
	default:
		return "interrupted"
	}
}

// ValidSSHConfiguration validates optional operator settings. Empty values
// leave native SSH unavailable through the loopback defaults.
func ValidSSHConfiguration(bind, host string) error {
	if bind != "" && net.ParseIP(bind) == nil {
		return errors.New("SSH bind address must be a literal IP address")
	}
	if host != "" && !validEditorSSHHost(host) {
		return errors.New("SSH public host must be a hostname or IP address")
	}
	return nil
}

func (m *Manager) nativeSSHConfigured() bool {
	ip := net.ParseIP(m.sshBind)
	if m.sshLocalOnly {
		// Local development: SSH is reachable only from this machine, so both the
		// listener and the published address must be loopback IPs.
		host := net.ParseIP(strings.Trim(m.sshPublicHost, "[]"))
		return ip != nil && ip.IsLoopback() && host != nil && host.IsLoopback()
	}
	if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsMulticast() {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(m.sshPublicHost, "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || host == "" {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return !ip.IsLoopback() && !ip.IsUnspecified() && !ip.IsLinkLocalUnicast() && !ip.IsMulticast()
	}
	return validEditorSSHHost(host)
}

func (m *Manager) nativeSSHTemplateAvailable(rec record) bool {
	info, err := os.Lstat(filepath.Join(stack.Dir(m.root, rec.Application), "compose.native-ssh.yaml"))
	return err == nil && info.Mode().IsRegular()
}

func (m *Manager) validateNativeDocroot(rec record) error {
	root, err := filepath.EvalSymlinks(m.root)
	if err != nil {
		return err
	}
	definition, _ := apps.Lookup(rec.Application)
	path := filepath.Join(root, rec.Slug, "files", filepath.FromSlash(definition.WorkspaceDir))
	actual, err := filepath.EvalSymlinks(path)
	info, statErr := os.Stat(path)
	if err != nil || actual != path || statErr != nil || !info.IsDir() {
		return fmt.Errorf("%w: a real document root is required", ErrConflict)
	}
	return nil
}

func (m *Manager) DevelopmentSSHStatus(slug string) (DevelopmentSSHStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return DevelopmentSSHStatus{}, err
	}
	return m.developmentSSHStatusLocked(rec), nil
}

func (m *Manager) developmentSSHStatusLocked(rec record) DevelopmentSSHStatus {
	status := DevelopmentSSHStatus{
		SSHStatus: SSHStatus{Enabled: nativeSSHOpen(rec), Port: rec.SSH.Port, Username: "www-data", Path: workspacePath(rec),
			HostKey: rec.SSH.HostKey, Fingerprints: []string{}},
		Hostname: m.sshPublicHost, IdleTimeoutSeconds: int(editorIdleTimeout / time.Second),
		IdleWarningSeconds: int(editorIdleWarning / time.Second),
		FirewallMode:       m.sshPolicy.Mode, PortStart: m.sshPolicy.PortStart, PortEnd: m.sshPolicy.PortEnd,
		State: developmentSSHState(rec),
	}
	if nativeSSHOpen(rec) {
		status.Fingerprints = append(status.Fingerprints, rec.SSH.Fingerprints...)
	} else {
		status.Port = rec.DevelopmentSSH.LastPort
	}
	if idle := m.nativeIdle[rec.Slug]; idle != nil && idle.generation == rec.DevelopmentSSH.Generation {
		expires := idle.expires.UTC()
		status.IdleExpiresAt = &expires
		status.IdleWarning = !time.Now().Before(expires.Add(-editorIdleWarning))
	}
	var reason string
	switch {
	case m.sshPolicy.Mode == "managed" && !m.sshFirewallActive:
		reason = "The managed worker SSH firewall is unavailable."
	case !m.nativeSSHConfigured():
		reason = "Configure an externally reachable SSH bind address and public host."
	case !m.nativeSSHTemplateAvailable(rec):
		reason = "The worker's native SSH runtime configuration is unavailable."
	case m.environmentAccessLocked(rec) != nil:
		reason = "A healthy environment with no active operation or recovery is required."
	case m.validateNativeDocroot(rec) != nil:
		reason = "The environment document root is unavailable or unsafe."
	case rec.DevelopmentSSH.State != "" && rec.DevelopmentSSH.State != "disabled" && rec.DevelopmentSSH.State != "enabled":
		reason = "SSH was interrupted or failed; disable it before retrying."
	case rec.DevelopmentSSH.State == "enabled":
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
		running, err := m.sshRunningContext(ctx, rec)
		cancel()
		if err != nil || !running || status.IdleExpiresAt == nil {
			reason = "SSH is unavailable or unmonitored; disable it before retrying."
		}
	case rec.SSH.State != "" && rec.SSH.State != "disabled" || len(rec.Editor.PublicKeys) != 0:
		reason = "Disable legacy SSH before enabling development SSH."
	}
	if reason == "" {
		status.Available = true
	} else {
		status.UnavailableReason = &reason
	}
	return status
}

func (m *Manager) ConfigureDevelopmentSSH(slug string, req SSHRequest) (DevelopmentSSHStatus, error) {
	keys, fingerprints, err := validateSSHKeys(req.PublicKeys)
	if err != nil {
		return DevelopmentSSHStatus{}, err
	}
	if req.Port < 0 || (req.Port != 0 && (req.Port < m.sshPolicy.PortStart || req.Port > m.sshPolicy.PortEnd)) {
		return DevelopmentSSHStatus{}, fmt.Errorf("%w: invalid SSH port", ErrInvalid)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return DevelopmentSSHStatus{}, err
	}
	if !m.nativeSSHConfigured() {
		return DevelopmentSSHStatus{}, fmt.Errorf("%w: externally reachable SSH bind and public host are required", ErrConflict)
	}
	if !m.nativeSSHTemplateAvailable(rec) {
		return DevelopmentSSHStatus{}, fmt.Errorf("%w: native SSH runtime configuration is unavailable", ErrConflict)
	}
	if err := m.environmentAccessLocked(rec); err != nil {
		return DevelopmentSSHStatus{}, err
	}
	if err := m.validateNativeDocroot(rec); err != nil {
		return DevelopmentSSHStatus{}, err
	}
	if rec.DevelopmentSSH.State != "" && rec.DevelopmentSSH.State != "disabled" && rec.DevelopmentSSH.State != "enabled" {
		return DevelopmentSSHStatus{}, fmt.Errorf("%w: disable interrupted SSH before retrying", ErrConflict)
	}
	if !nativeSSHOpen(rec) && (rec.SSH.State != "" && rec.SSH.State != "disabled" || len(rec.Editor.PublicKeys) != 0) {
		return DevelopmentSSHStatus{}, fmt.Errorf("%w: disable legacy SSH and close its editor session first", ErrConflict)
	}
	if req.Port == 0 && rec.DevelopmentSSH.State == "enabled" {
		req.Port = rec.SSH.Port
	}
	if req.Port == 0 && rec.DevelopmentSSH.LastPort >= m.sshPolicy.PortStart && rec.DevelopmentSSH.LastPort <= m.sshPolicy.PortEnd {
		sites, listErr := m.listLocked()
		if listErr != nil {
			return DevelopmentSSHStatus{}, listErr
		}
		reserved, listErr := m.reservedPorts(sites)
		if listErr != nil {
			return DevelopmentSSHStatus{}, listErr
		}
		free := true
		for _, site := range reserved {
			if site.Port == rec.DevelopmentSSH.LastPort {
				free = false
				break
			}
		}
		if free {
			listener, listenErr := net.Listen("tcp", net.JoinHostPort(m.sshBind, fmt.Sprint(rec.DevelopmentSSH.LastPort)))
			if listenErr == nil {
				_ = listener.Close()
				req.Port = rec.DevelopmentSSH.LastPort
			}
		}
	}
	generation, err := randomHex(32)
	if err != nil {
		return DevelopmentSSHStatus{}, err
	}
	rec.DevelopmentSSH.State, rec.DevelopmentSSH.Generation = "updating", generation
	if err := m.writeRecord(rec); err != nil {
		return DevelopmentSSHStatus{}, err
	}
	if err := m.reconcileSSHFirewall(m.ctx); err != nil {
		cleanup := m.runSSH(rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard)
		return DevelopmentSSHStatus{}, errors.Join(err, cleanup)
	}
	dir := filepath.Join(m.root, slug, "ssh")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return DevelopmentSSHStatus{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "worker-heartbeat"), nil, 0600); err != nil {
		return DevelopmentSSHStatus{}, err
	}
	m.nativeIdle[slug] = &editorIdleState{generation: generation, expires: time.Now().Add(editorIdleTimeout), samples: make(map[string]string)}
	ctx, cancel := context.WithTimeout(m.ctx, 120*time.Second)
	defer cancel()
	if _, err := m.configureSSHContextLocked(ctx, rec, req, keys, fingerprints); err != nil {
		return DevelopmentSSHStatus{}, err
	}
	rec, err = m.lifecycleRecord(slug)
	if err != nil {
		return DevelopmentSSHStatus{}, err
	}
	if err := m.checkEditorSSH(ctx, rec); err != nil {
		return DevelopmentSSHStatus{}, err
	}
	rec.DevelopmentSSH.State = "enabled"
	rec.DevelopmentSSH.LastPort = rec.SSH.Port
	if err := m.writeRecord(rec); err != nil {
		return DevelopmentSSHStatus{}, err
	}
	if err := m.reconcileSSHFirewall(ctx); err != nil {
		cleanup := m.runSSHContext(ctx, rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard)
		rec.DevelopmentSSH.State = "failed"
		return DevelopmentSSHStatus{}, errors.Join(err, cleanup, m.writeRecord(rec))
	}
	m.nativeIdle[slug] = &editorIdleState{generation: generation, expires: time.Now().Add(editorIdleTimeout), samples: make(map[string]string)}
	return m.developmentSSHStatusLocked(rec), nil
}

func (m *Manager) DisableDevelopmentSSH(slug string) (DevelopmentSSHStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return DevelopmentSSHStatus{}, err
	}
	return m.disableDevelopmentSSHLocked(rec, m.ctx)
}

func (m *Manager) disableDevelopmentSSHLocked(rec record, ctx context.Context) (DevelopmentSSHStatus, error) {
	if !nativeSSHOpen(rec) {
		return m.developmentSSHStatusLocked(rec), nil
	}
	rec.DevelopmentSSH.State = "disabling"
	if err := m.writeRecord(rec); err != nil {
		return DevelopmentSSHStatus{}, err
	}
	firewallErr := m.reconcileSSHFirewall(ctx)
	if _, err := m.disableSSHLocked(rec, ctx); err != nil || firewallErr != nil {
		return DevelopmentSSHStatus{}, errors.Join(err, firewallErr)
	}
	if err := os.Remove(filepath.Join(m.root, rec.Slug, "ssh", "user_keys")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return DevelopmentSSHStatus{}, err
	}
	rec, err := m.lifecycleRecord(rec.Slug)
	if err != nil {
		return DevelopmentSSHStatus{}, err
	}
	rec.DevelopmentSSH.State, rec.DevelopmentSSH.Generation = "disabled", ""
	if err := m.writeRecord(rec); err != nil {
		return DevelopmentSSHStatus{}, err
	}
	delete(m.nativeIdle, rec.Slug)
	return m.developmentSSHStatusLocked(rec), nil
}

func (m *Manager) recoverDevelopmentSSH() error {
	list, err := m.listStartupSites()
	if err != nil {
		return err
	}
	for _, site := range list {
		rec, err := m.lifecycleRecord(site.Slug)
		if err != nil {
			return err
		}
		if !nativeSSHOpen(rec) {
			continue
		}
		// Stop before accepting requests: process-local activity cannot survive restart.
		if err := m.runSSH(rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard); err != nil {
			return fmt.Errorf("stop interrupted development SSH for %s: %w", rec.Slug, err)
		}
		rec.DevelopmentSSH.State = "failed"
		if err := m.writeRecord(rec); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) checkDevelopmentSSHIdle(ctx context.Context, now func() time.Time) {
	m.mu.Lock()
	var records []record
	for slug, idle := range m.nativeIdle {
		rec, err := m.lifecycleRecord(slug)
		if err == nil && rec.DevelopmentSSH.Generation == idle.generation && nativeSSHOpen(rec) {
			records = append(records, rec)
		}
	}
	if err := m.reconcileSSHFirewall(ctx); err != nil {
		for _, rec := range records {
			stop, cancel := context.WithTimeout(ctx, 10*time.Second)
			cleanup := m.runSSHContext(stop, rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard)
			cancel()
			rec.DevelopmentSSH.State = "failed"
			err = errors.Join(err, cleanup, m.writeRecord(rec))
		}
		slog.Error("worker SSH firewall reconciliation failed; attempted to stop native listeners", "error", err)
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()
	for _, rec := range records {
		probe, cancel := context.WithTimeout(ctx, 3*time.Second)
		output := &boundedOutput{limit: 256 * 1024}
		err := m.editorTerminalCommand(probe, rec, "ssh", editorActivitySample, output)
		cancel()
		m.mu.Lock()
		idle := m.nativeIdle[rec.Slug]
		if idle == nil || idle.generation != rec.DevelopmentSSH.Generation {
			m.mu.Unlock()
			continue
		}
		at := now()
		if err == nil {
			terminal, activity, ok := strings.Cut(output.buffer.String(), editorActivityMarker+"\n")
			if ok {
				for channel, sample := range map[string]string{"ssh": terminal, "extension": activity} {
					if previous, found := idle.samples[channel]; found && previous != sample && rec.DevelopmentSSH.State == "enabled" {
						idle.expires, idle.warned = at.Add(editorIdleTimeout), false
					}
					idle.samples[channel] = sample
				}
			}
		}
		expired := !at.Before(idle.expires)
		warn := !expired && !idle.warned && !at.Before(idle.expires.Add(-editorIdleWarning))
		if warn {
			idle.warned = true
		}
		if expired {
			current, readErr := m.lifecycleRecord(rec.Slug)
			if readErr == nil && current.DevelopmentSSH.Generation == idle.generation {
				_, err = m.disableDevelopmentSSHLocked(current, ctx)
				if err != nil {
					slog.Error("disable idle development SSH; retrying", "site", rec.Slug, "error", err)
				}
			}
			m.mu.Unlock()
			continue
		}
		statusRec := rec
		statusRec.Editor.State, statusRec.Editor.Generation = rec.DevelopmentSSH.State, rec.DevelopmentSSH.Generation
		script := editorIdleStatusScript(statusRec, idle, at)
		if warn {
			script += strings.ReplaceAll(editorTerminalWarning, "Theme editor", "SSH access") + "\n" + editorTerminalSample
		}
		m.mu.Unlock()
		if err == nil {
			warning, cancel := context.WithTimeout(ctx, 3*time.Second)
			sample := &boundedOutput{limit: 256 * 1024}
			err := m.editorTerminalCommand(warning, rec, "ssh", script, sample)
			cancel()
			if err == nil && warn {
				m.mu.Lock()
				if idle := m.nativeIdle[rec.Slug]; idle != nil && idle.generation == rec.DevelopmentSSH.Generation {
					idle.samples["ssh"] = sample.buffer.String()
				}
				m.mu.Unlock()
			}
		}
	}
}
