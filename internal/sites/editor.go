package sites

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

type editorRecord struct {
	State      string   `json:"state,omitempty"`
	Port       int      `json:"port,omitempty"`
	Generation string   `json:"generation,omitempty"`
	PublicKeys []string `json:"public_keys,omitempty"`
}

type ThemeEditorStatus struct {
	State                    string     `json:"state"`
	ThemePath                string     `json:"theme_path"`
	BrowserAvailable         bool       `json:"browser_available"`
	BrowserUnavailableReason *string    `json:"browser_unavailable_reason"`
	DesktopAvailable         bool       `json:"desktop_available"`
	DesktopUnavailableReason *string    `json:"desktop_unavailable_reason"`
	SSHHost                  string     `json:"ssh_host"`
	SSH                      *SSHStatus `json:"ssh"`
	Error                    *string    `json:"error"`
	IdleTimeoutSeconds       int        `json:"idle_timeout_seconds"`
	IdleWarningSeconds       int        `json:"idle_warning_seconds"`
	IdleExpiresAt            *time.Time `json:"idle_expires_at"`
	IdleWarning              bool       `json:"idle_warning"`
}

type ThemeEditorDesktopRequest struct {
	PublicKey string `json:"public_key"`
}

type ThemeEditorBrowserSession struct {
	URL    string `json:"url"`
	Ticket string `json:"ticket"`
}

type editorBackend struct {
	url        *url.URL
	cookie     string
	generation string
}

type editorPreparation struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func validEditorSSHHost(host string) bool {
	if net.ParseIP(host) != nil {
		return true
	}
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(strings.TrimSuffix(host, "."), ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z') && !(c >= 'A' && c <= 'Z') && !(c >= '0' && c <= '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

func editorOpen(rec record) bool {
	return rec.Editor.State != "" && rec.Editor.State != "stopped"
}

func themePath(rec record) string {
	theme := rec.ThemeSlug
	if theme == "" {
		theme = rec.Slug
	}
	return "/var/www/html/public/wp-content/themes/" + theme
}

func (m *Manager) validateEditorTheme(rec record) error {
	root, err := filepath.EvalSymlinks(m.root)
	if err != nil {
		return err
	}
	path := filepath.Join(root, rec.Slug, "files", "public", "wp-content", "themes", filepath.Base(themePath(rec)))
	actual, err := filepath.EvalSymlinks(path)
	info, statErr := os.Stat(path)
	if err != nil || actual != path || statErr != nil || !info.IsDir() {
		return fmt.Errorf("%w: a real, existing development theme directory is required", ErrConflict)
	}
	return nil
}

func (m *Manager) ThemeEditorSupported() bool { return m != nil }

func (m *Manager) recoverEditors() error {
	list, err := m.listStartupSites()
	if err != nil {
		return err
	}
	for _, site := range list {
		rec, err := m.lifecycleRecord(site.Slug)
		if err != nil {
			rec, err = m.runtimeRecoveryRecord(site.Slug)
		}
		if err != nil {
			return err
		}
		if editorOpen(rec) {
			// Never resume tickets or trust an editor left running by a prior process.
			rec.Editor.State = "failed"
			if err := m.writeRecord(rec); err != nil {
				return err
			}
			// A process restart must not leave an SSH workspace running
			// indefinitely outside the process-local idle monitor.
			m.editorIdle[rec.Slug] = &editorIdleState{
				generation: rec.Editor.Generation, expires: time.Now(), samples: make(map[string]string),
			}
		}
	}
	return nil
}

func (m *Manager) editorAccessLocked(rec record) error {
	if rec.Environment != "development" {
		return fmt.Errorf("%w: theme editing requires an explicit development environment", ErrConflict)
	}
	return m.environmentAccessLocked(rec)
}

// environmentAccessLocked requires a healthy environment whose group has no
// active operation, recovery or synchronization, for any environment type.
func (m *Manager) environmentAccessLocked(rec record) error {
	if rec.ThemeSlug != "" && !slugPattern.MatchString(rec.ThemeSlug) {
		return fmt.Errorf("%w: invalid theme identity", ErrConflict)
	}
	if _, exists := m.syncRuns[groupRoot(rec)]; exists {
		return fmt.Errorf("%w: synchronization or recovery is active", ErrConflict)
	}
	if rec.Status != "ready" || rec.Operation != "" {
		return fmt.Errorf("%w: a ready site with no operation or recovery is required", ErrConflict)
	}
	members, err := m.listLocked()
	if err != nil {
		return err
	}
	for _, site := range members {
		member, err := m.readRecord(site.Slug)
		if err != nil {
			return err
		}
		if groupRoot(member) != groupRoot(rec) {
			continue
		}
		if member.Operation != "" || member.RuntimeUpgradeID != "" || (member.Status != "ready" && member.Status != "stopped" && member.Status != "removed") {
			return fmt.Errorf("%w: the environment group has an active operation or unresolved recovery", ErrConflict)
		}
	}
	site, err := m.observeRuntimeLocked(rec)
	if err != nil {
		return err
	}
	if site.Status != "ready" {
		return fmt.Errorf("%w: environment containers are not running and healthy", ErrConflict)
	}
	return nil
}

func (m *Manager) ThemeEditorStatus(slug string) (ThemeEditorStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return ThemeEditorStatus{}, err
	}
	return m.editorStatusLocked(rec), nil
}

func (m *Manager) editorStatusLocked(rec record) ThemeEditorStatus {
	status := ThemeEditorStatus{State: rec.Editor.State, ThemePath: themePath(rec), SSHHost: m.sshPublicHost}
	m.editorIdleStatusLocked(rec.Slug, &status, time.Now())
	if status.State == "" {
		status.State = "stopped"
	}
	if err := m.editorAccessLocked(rec); err != nil {
		reason := "Theme editing requires a healthy, running development environment with no operation or recovery in progress."
		status.BrowserUnavailableReason, status.DesktopUnavailableReason = &reason, &reason
		if status.State == "ready" {
			status.State = "failed"
			status.Error = stringPointer("The development environment is unavailable or fenced. Stop the editor before retrying.")
			slog.Warn("editor access unavailable; revoking browser sessions", "site", rec.Slug, "error", err)
			// observeRuntimeLocked may have reconciled the lifecycle record.
			if current, readErr := m.lifecycleRecord(rec.Slug); readErr == nil {
				current.Editor.State = "failed"
				if saveErr := m.writeRecord(current); saveErr != nil {
					slog.Error("persist fenced editor state", "site", rec.Slug, "error", saveErr)
				}
			}
			if m.editor != nil {
				m.editor.revoke(rec.Slug)
			}
		}
		if status.State == "failed" && status.Error == nil {
			status.Error = stringPointer("The editor requires explicit stop before retrying.")
		}
		return status
	}
	status.DesktopAvailable = true
	sshCtx, cancelSSH := context.WithTimeout(m.ctx, 5*time.Second)
	defer cancelSSH()
	if ssh, err := m.sshStatusContextLocked(sshCtx, rec); err == nil {
		status.SSH = &ssh
	} else {
		status.DesktopAvailable = false
		status.DesktopUnavailableReason = stringPointer("Resolve the interrupted or unavailable SSH service first.")
	}
	if status.State == "failed" {
		status.Error = stringPointer("Editor preparation failed or was interrupted. Stop the editor before retrying; inspect worker logs.")
	}
	if status.State == "ready" && m.editor != nil && rec.Editor.Port != 0 {
		backend, ok := m.editorBackends[rec.Slug]
		if !ok || backend.generation != rec.Editor.Generation || !editorHealthyWithRetry(m.ctx, rec.Slug, backend) {
			status.State = "failed"
			status.Error = stringPointer("Editor service is unavailable. Stop the editor before retrying.")
			slog.Warn("editor backend unavailable; revoking browser sessions", "site", rec.Slug)
			rec.Editor.State = "failed"
			if err := m.writeRecord(rec); err != nil {
				slog.Error("persist unavailable editor state", "site", rec.Slug, "error", err)
			}
			m.editor.revoke(rec.Slug)
		}
	}
	status.BrowserAvailable = m.editor != nil
	if !status.BrowserAvailable {
		status.BrowserUnavailableReason = stringPointer("The worker browser editor gateway is not configured or running.")
	}
	if status.State == "failed" || status.State == "starting" {
		status.DesktopAvailable = false
		reason := "Wait for editor preparation to finish."
		if status.State == "failed" {
			reason = "Stop the failed editor before retrying."
		}
		status.DesktopUnavailableReason = &reason
	}
	return status
}

func (m *Manager) StartThemeEditor(slug string) (ThemeEditorStatus, error) {
	operation, err := m.emergency.begin(m.ctx, slug)
	if err != nil {
		return ThemeEditorStatus{}, err
	}
	transferred := false
	defer func() {
		if !transferred {
			m.emergency.finish(operation)
		}
	}()
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := operation.ctx.Err(); err != nil {
		return ThemeEditorStatus{}, err
	}
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return ThemeEditorStatus{}, err
	}
	if err := m.editorAccessLocked(rec); err != nil {
		return ThemeEditorStatus{}, err
	}
	if err := m.assertReservationsWithinBudget(); err != nil {
		return ThemeEditorStatus{}, err
	}
	if editorOpen(rec) {
		if rec.Editor.State == "failed" {
			return ThemeEditorStatus{}, fmt.Errorf("%w: stop the failed editor before retrying", ErrConflict)
		}
		if rec.Editor.State == "starting" || rec.Editor.Port != 0 || m.editor == nil {
			return m.editorStatusLocked(rec), nil
		}
	} else {
		if err := m.syncConflictWithNativeLocked(rec, false); err != nil {
			return ThemeEditorStatus{}, err
		}
	}
	// Refuse symlinked theme paths before opening the development workspace.
	if err := m.validateEditorTheme(rec); err != nil {
		return ThemeEditorStatus{}, err
	}
	generation := rec.Editor.Generation
	if generation == "" {
		generation, err = randomHex(32)
	}
	if err != nil {
		return ThemeEditorStatus{}, err
	}
	rec.Editor = editorRecord{State: "starting", Generation: generation, PublicKeys: rec.Editor.PublicKeys}
	if m.editor == nil {
		rec.Editor.State = "ready"
		if err := m.writeRecord(rec); err != nil {
			return ThemeEditorStatus{}, err
		}
		m.ensureEditorIdleLocked(rec, time.Now())
		return m.editorStatusLocked(rec), nil
	}
	existing, err := m.listLocked()
	if err != nil {
		return ThemeEditorStatus{}, err
	}
	reserved, err := m.reservedPorts(existing)
	if err != nil {
		return ThemeEditorStatus{}, err
	}
	port, err := chooseSSHPort(reserved, "127.0.0.1")
	if err != nil {
		return ThemeEditorStatus{}, err
	}
	rec.Editor.Port = port
	if err := m.writeRecord(rec); err != nil {
		return ThemeEditorStatus{}, err
	}
	m.jobs.Add(1)
	ctx, cancel := context.WithTimeout(operation.ctx, 5*time.Minute)
	preparation := &editorPreparation{cancel: cancel, done: make(chan struct{})}
	m.editorPreparations[slug] = preparation
	transferred = true
	go func() {
		defer m.emergency.finish(operation)
		m.prepareEditor(ctx, rec, preparation)
	}()
	return m.editorStatusLocked(rec), nil
}

func (m *Manager) prepareEditor(ctx context.Context, rec record, preparation *editorPreparation) {
	defer m.jobs.Done()
	defer close(preparation.done)
	defer preparation.cancel()
	password, err := randomHex(32)
	stage := "private workspace credential"
	dir := filepath.Join(m.root, rec.Slug, "editor")
	if err == nil {
		err = os.MkdirAll(dir, 0700)
	}
	if err == nil {
		err = writePrivateFile(filepath.Join(dir, "password"), []byte(password))
	}
	if err == nil {
		stage = "build and start isolated editor sidecar"
		err = m.runEditor(ctx, rec, []string{"up", "-d", "--build", "--no-deps", "--force-recreate", "editor"}, io.Discard)
	}
	var backend editorBackend
	if err == nil {
		stage = "authenticate and health-check code-server"
		backend, err = loginEditor(ctx, rec, password)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	defer delete(m.editorPreparations, rec.Slug)
	err = errors.Join(err, ctx.Err())
	current, readErr := m.lifecycleRecord(rec.Slug)
	if readErr != nil {
		slog.Error("read prepared editor record", "site", rec.Slug, "error", readErr)
		return
	}
	if current.Editor.Generation != rec.Editor.Generation {
		slog.Error("editor preparation generation changed", "site", rec.Slug)
		return
	}
	rec = current
	if err == nil {
		err = m.editorAccessLocked(rec)
		// Keep any lifecycle reconciliation performed by the observation.
		if current, readErr := m.lifecycleRecord(rec.Slug); readErr == nil {
			rec = current
		}
	}
	if err != nil {
		// Container output is deliberately discarded: startup can include authentication material.
		slog.Error("theme editor preparation failed", "site", rec.Slug, "project", rec.Project, "stage", stage, "error", err)
		rec.Editor.State = "failed"
	} else {
		rec.Editor.State = "ready"
		m.editorBackends[rec.Slug] = backend
	}
	if saveErr := m.writeRecord(rec); saveErr != nil {
		delete(m.editorBackends, rec.Slug)
		slog.Error("persist theme editor preparation", "site", rec.Slug, "error", saveErr)
	} else if rec.Editor.State == "ready" {
		m.ensureEditorIdleLocked(rec, time.Now())
	}
}

func (m *Manager) StopThemeEditor(slug string) (ThemeEditorStatus, error) {
	return m.stopThemeEditor(slug, "", time.Time{})
}

func (m *Manager) stopThemeEditor(slug, generation string, expiredAt time.Time) (ThemeEditorStatus, error) {
	operation, err := m.emergency.begin(m.ctx, slug)
	if err != nil {
		return ThemeEditorStatus{}, err
	}
	defer m.emergency.finish(operation)
	m.mu.Lock()
	if err := operation.ctx.Err(); err != nil {
		m.mu.Unlock()
		return ThemeEditorStatus{}, err
	}
	if !expiredAt.IsZero() {
		idle := m.editorIdle[slug]
		if idle == nil || idle.generation != generation || idle.expires.After(expiredAt) {
			m.mu.Unlock()
			return ThemeEditorStatus{}, nil
		}
	}
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		m.mu.Unlock()
		return ThemeEditorStatus{}, err
	}
	if rec.Editor.State == "starting" {
		preparation := m.editorPreparations[slug]
		if preparation != nil {
			preparation.cancel()
			m.mu.Unlock()
			select {
			case <-preparation.done:
				return m.stopThemeEditor(slug, generation, expiredAt)
			case <-time.After(10 * time.Second):
				return ThemeEditorStatus{}, fmt.Errorf("%w: editor preparation is cancelling; retry close shortly", ErrConflict)
			}
		}
		// A persisted starting state without a live preparation is interrupted.
		rec.Editor.State = "failed"
	}
	defer m.mu.Unlock()
	if !editorOpen(rec) {
		return m.editorStatusLocked(rec), nil
	}
	if m.editor != nil {
		m.editor.revoke(slug)
	}
	delete(m.editorBackends, slug)
	// Persist the fence before stopping anything; failures must require explicit recovery.
	rec.Editor.State = "failed"
	if err := m.writeRecord(rec); err != nil {
		return ThemeEditorStatus{}, err
	}
	ctx, cancel := context.WithTimeout(operation.ctx, 30*time.Second)
	defer cancel()
	if rec.Editor.Port != 0 {
		if err := m.runEditor(ctx, rec, []string{"rm", "-s", "-f", "editor"}, io.Discard); err != nil {
			return ThemeEditorStatus{}, fmt.Errorf("stop theme editor: %w", err)
		}
	}
	if !nativeSSHOpen(rec) {
		if _, err := m.disableSSHLocked(rec, ctx); err != nil {
			return ThemeEditorStatus{}, err
		}
	}
	rec, err = m.lifecycleRecord(slug)
	if err != nil {
		return ThemeEditorStatus{}, err
	}
	rec.Editor = editorRecord{State: "stopped"}
	if err := m.writeRecord(rec); err != nil {
		return ThemeEditorStatus{}, err
	}
	delete(m.editorIdle, slug)
	return m.editorStatusLocked(rec), nil
}

func (m *Manager) ThemeEditorDesktop(slug string, req ThemeEditorDesktopRequest) (ThemeEditorStatus, error) {
	newKey, newFP, err := validateSSHKeys([]string{req.PublicKey})
	if err != nil {
		return ThemeEditorStatus{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return ThemeEditorStatus{}, err
	}
	if err := m.editorAccessLocked(rec); err != nil {
		return ThemeEditorStatus{}, err
	}
	if nativeSSHOpen(rec) {
		return ThemeEditorStatus{}, fmt.Errorf("%w: disable development SSH before using legacy desktop SSH", ErrConflict)
	}
	if err := m.assertReservationsWithinBudget(); err != nil {
		return ThemeEditorStatus{}, err
	}
	if !editorOpen(rec) {
		if err := m.syncConflictLocked(rec); err != nil {
			return ThemeEditorStatus{}, err
		}
		if err := m.validateEditorTheme(rec); err != nil {
			return ThemeEditorStatus{}, err
		}
		generation, err := randomHex(32)
		if err != nil {
			return ThemeEditorStatus{}, err
		}
		rec.Editor = editorRecord{State: "ready", Generation: generation}
		if err := m.writeRecord(rec); err != nil {
			return ThemeEditorStatus{}, err
		}
	}
	if rec.Editor.State != "ready" {
		return ThemeEditorStatus{}, fmt.Errorf("%w: wait for editor preparation or stop the failed editor", ErrConflict)
	}
	keys, fps, err := m.userSSHKeys(rec)
	if err != nil {
		return ThemeEditorStatus{}, err
	}
	found := false
	for _, fp := range fps {
		found = found || fp == newFP[0]
	}
	if !found {
		for _, line := range rec.Editor.PublicKeys {
			_, fingerprints, err := validateSSHKeys([]string{line})
			if err != nil {
				return ThemeEditorStatus{}, err
			}
			found = found || fingerprints[0] == newFP[0]
		}
		if !found {
			if len(rec.Editor.PublicKeys) >= 32 {
				return ThemeEditorStatus{}, fmt.Errorf("%w: too many workspace SSH keys", ErrInvalid)
			}
			rec.Editor.PublicKeys = append(rec.Editor.PublicKeys, strings.TrimSpace(string(newKey)))
		}
	}
	if err := m.writeRecord(rec); err != nil {
		return ThemeEditorStatus{}, err
	}
	ctx, cancel := context.WithTimeout(m.ctx, 120*time.Second)
	defer cancel()
	if _, err := m.configureSSHContextLocked(ctx, rec, SSHRequest{Port: rec.SSH.Port}, keys, fps); err != nil {
		return ThemeEditorStatus{}, err
	}
	rec, err = m.lifecycleRecord(slug)
	if err != nil {
		return ThemeEditorStatus{}, err
	}
	if err := m.checkEditorSSH(ctx, rec); err != nil {
		rec.Editor.State = "failed"
		return ThemeEditorStatus{}, errors.Join(err, m.writeRecord(rec))
	}
	m.ensureEditorIdleLocked(rec, time.Now())
	return m.editorStatusLocked(rec), nil
}

func (m *Manager) waitForEditorSSH(ctx context.Context, rec record) error {
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(rec.SSH.HostKey))
	if err != nil {
		return errors.New("invalid developer SSH host key")
	}
	host := m.sshBind
	if net.ParseIP(host).IsUnspecified() {
		host = "127.0.0.1"
		if strings.Contains(m.sshBind, ":") {
			host = "::1"
		}
	}
	address := net.JoinHostPort(host, strconv.Itoa(rec.SSH.Port))
	for {
		dialer := net.Dialer{Timeout: 2 * time.Second}
		conn, err := dialer.DialContext(ctx, "tcp", address)
		if err == nil {
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			matched := false
			config := &ssh.ClientConfig{User: "www-data", HostKeyCallback: func(host string, addr net.Addr, offered ssh.PublicKey) error {
				err := ssh.FixedHostKey(key)(host, addr, offered)
				matched = err == nil
				return err
			}}
			client, _, _, _ := ssh.NewClientConn(conn, address, config)
			if client != nil {
				_ = client.Close()
			}
			_ = conn.Close()
			// Authentication is intentionally not attempted: private client keys
			// never reach the worker. A pinned host-key exchange proves readiness.
			if matched {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("developer SSH did not become ready before the preparation deadline")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (m *Manager) ThemeEditorBrowser(slug string) (ThemeEditorBrowserSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return ThemeEditorBrowserSession{}, err
	}
	status := m.editorStatusLocked(rec)
	if !status.BrowserAvailable || status.State != "ready" || rec.Editor.Port == 0 {
		return ThemeEditorBrowserSession{}, fmt.Errorf("%w: browser theme editor is not ready", ErrConflict)
	}
	return m.editor.mint(rec)
}

func (m *Manager) runEditor(ctx context.Context, rec record, operation []string, output io.Writer) error {
	args := []string{"compose", "-p", rec.Project, "-f", filepath.Join(m.runtimeTemplates(rec), "compose.editor.yaml"), "--profile", "editor"}
	args = append(args, operation...)
	dir := filepath.Join(m.root, rec.Slug, "editor")
	env := append(m.environment(rec, Request{}),
		"EDITOR_PORT="+strconv.Itoa(rec.Editor.Port),
		"EDITOR_THEME_PATH="+themePath(rec),
		"EDITOR_PASSWORD_PATH="+filepath.Join(dir, "password"))
	return m.runner.Run(ctx, m.engine, args, env, output)
}

var editorHTTP = &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func loginEditor(ctx context.Context, rec record, password string) (editorBackend, error) {
	target, _ := url.Parse("http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(rec.Editor.Port)))
	backend := editorBackend{url: target, generation: rec.Editor.Generation}
	for {
		form := url.Values{"password": {password}}
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, target.String()+"/login", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		res, err := editorHTTP.Do(req)
		if err == nil {
			for _, cookie := range res.Cookies() {
				if cookie.Name == "code-server-session" {
					backend.cookie = cookie.Name + "=" + cookie.Value
				}
			}
			_ = res.Body.Close()
			if backend.cookie != "" && editorHealthy(ctx, backend) {
				return backend, nil
			}
		}
		select {
		case <-ctx.Done():
			return editorBackend{}, errors.New("code-server did not become authenticated and healthy before preparation deadline")
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func editorHealthy(ctx context.Context, backend editorBackend) bool {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, backend.url.String()+"/?folder=/", nil)
	req.Header.Set("Cookie", backend.cookie)
	res, err := editorHTTP.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	return res.StatusCode == http.StatusOK
}

func editorHealthyWithRetry(ctx context.Context, slug string, backend editorBackend) bool {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if editorHealthy(ctx, backend) {
		return true
	}
	slog.Warn("editor backend health check failed; retrying", "site", slug)
	timer := time.NewTimer(100 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return editorHealthy(ctx, backend)
	}
}
