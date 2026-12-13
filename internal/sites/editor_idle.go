package sites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const editorIdleTimeout = 30 * time.Minute
const editorIdleWarning = 5 * time.Minute
const editorIdleBridge = "/home/www-data/.aeris-editor"
const editorActivityMarker = "__AERIS_EDITOR_ACTIVITY__"

type editorIdleState struct {
	generation string
	expires    time.Time
	warned     bool
	samples    map[string]string
}

func (m *Manager) ensureEditorIdleLocked(rec record, now time.Time) {
	if idle := m.editorIdle[rec.Slug]; idle != nil && idle.generation == rec.Editor.Generation {
		return
	}
	m.editorIdle[rec.Slug] = &editorIdleState{
		generation: rec.Editor.Generation, expires: now.Add(editorIdleTimeout), samples: make(map[string]string),
	}
}

func (m *Manager) editorActivityLocked(slug, generation string, now time.Time) bool {
	idle := m.editorIdle[slug]
	if idle == nil || idle.generation != generation || !now.Before(idle.expires) {
		return false
	}
	idle.expires, idle.warned = now.Add(editorIdleTimeout), false
	return true
}

func (m *Manager) editorIdleStatusLocked(slug string, status *ThemeEditorStatus, now time.Time) {
	status.IdleTimeoutSeconds = int(editorIdleTimeout / time.Second)
	status.IdleWarningSeconds = int(editorIdleWarning / time.Second)
	if idle := m.editorIdle[slug]; idle != nil {
		expires := idle.expires.UTC()
		status.IdleExpiresAt = &expires
		status.IdleWarning = !now.Before(expires.Add(-editorIdleWarning))
	}
}

func (m *Manager) startEditorIdleMonitor() {
	ctx, cancel := context.WithCancel(m.ctx)
	m.editorIdleCancel, m.editorIdleDone = cancel, make(chan struct{})
	m.nativeHeartbeatDone = make(chan struct{})
	go func() {
		defer close(m.nativeHeartbeatDone)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				m.mu.Lock()
				for slug := range m.nativeIdle {
					path := filepath.Join(m.root, slug, "ssh", "worker-heartbeat")
					if err := os.Chtimes(path, now, now); err != nil {
						slog.Error("refresh development SSH watchdog", "site", slug, "error", err)
					}
				}
				m.mu.Unlock()
			}
		}
	}()
	go func() {
		defer close(m.editorIdleDone)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.checkEditorIdle(ctx, time.Now)
				m.checkDevelopmentSSHIdle(ctx, time.Now)
			}
		}
	}()
}

// Linux updates PTY atime on terminal reads and mtime on terminal writes.
// Unlike process or network byte counters, these exclude transport heartbeats
// and background socket I/O. stat does not itself touch either timestamp.
const editorTerminalSample = `
for terminal in /dev/pts/[0-9]*; do
  [ -c "$terminal" ] || continue
  stat -c '%n %Y %X' "$terminal" || exit 1
done
`

const editorActivitySample = editorTerminalSample + `
printf '__AERIS_EDITOR_ACTIVITY__\n'
if [ -f /home/www-data/.aeris-editor/activity ]; then
  stat -c '%y %i %s' /home/www-data/.aeris-editor/activity || exit 1
fi
`

const editorTerminalWarning = `
for terminal in /dev/pts/[0-9]*; do
  [ -c "$terminal" ] || continue
  timeout 1 sh -c 'printf "\r\n[Aeris] Theme editor closes after 30 minutes idle (5 minutes or less remain). Type or produce terminal output to keep working; save your files.\r\n" > "$1"' sh "$terminal" || exit 1
done
`

func (m *Manager) editorTerminalCommand(ctx context.Context, rec record, service, script string, output io.Writer) error {
	operation := []string{"exec", "-T", "--user", "www-data", service, "sh", "-c", script}
	if service == "ssh" {
		return m.runSSHContext(ctx, rec, operation, output)
	}
	return m.runEditor(ctx, rec, operation, output)
}

func (m *Manager) editorActivitySamples(ctx context.Context, rec record) (map[string]string, error) {
	samples := make(map[string]string)
	var errs []error
	for _, service := range []string{"ssh", "editor"} {
		if service == "ssh" && (rec.SSH.State != "enabled" || nativeSSHOpen(rec)) || service == "editor" && rec.Editor.Port == 0 {
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		output := &boundedOutput{limit: 256 * 1024}
		err := m.editorTerminalCommand(probeCtx, rec, service, editorActivitySample, output)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("%s terminal activity: %w", service, err))
			continue
		}
		terminal, activity, found := strings.Cut(output.buffer.String(), editorActivityMarker+"\n")
		if !found {
			errs = append(errs, fmt.Errorf("%s activity sample is incomplete", service))
			continue
		}
		samples[service] = terminal
		samples[service+":extension"] = activity
	}
	return samples, errors.Join(errs...)
}

func editorIdleStatusScript(rec record, idle *editorIdleState, now time.Time) string {
	expires := idle.expires.UTC()
	payload, _ := json.Marshal(struct {
		State      string    `json:"state"`
		Generation string    `json:"generation"`
		UpdatedAt  time.Time `json:"updated_at"`
		Timeout    int       `json:"idle_timeout_seconds"`
		Warning    int       `json:"idle_warning_seconds"`
		Expires    time.Time `json:"idle_expires_at"`
	}{
		rec.Editor.State, idle.generation, now.UTC(),
		int(editorIdleTimeout / time.Second), int(editorIdleWarning / time.Second), expires,
	})
	return "umask 077\nmkdir -p " + editorIdleBridge + " || exit 1\n" +
		"printf '%s' '" + strings.ReplaceAll(string(payload), "'", "'\\''") +
		"' > " + editorIdleBridge + "/idle-status.json.next && mv -f " +
		editorIdleBridge + "/idle-status.json.next " + editorIdleBridge + "/idle-status.json || exit 1\n"
}

func (m *Manager) publishEditorIdle(ctx context.Context, rec record, script string, samples map[string]string, warn bool) {
	for _, service := range []string{"ssh", "editor"} {
		if _, exists := samples[service]; !exists {
			continue
		}
		command := script
		if warn {
			command += editorTerminalWarning + "\n" + editorTerminalSample
		}
		writeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		output := &boundedOutput{limit: 256 * 1024}
		err := m.editorTerminalCommand(writeCtx, rec, service, command, output)
		cancel()
		if err != nil {
			slog.Warn("publish editor idle status/warning", "site", rec.Slug, "service", service, "error", err)
		} else if warn {
			// Only the PTY sample is rebased: writing a notice must not
			// swallow concurrent real input from the native extension.
			m.mu.Lock()
			if idle := m.editorIdle[rec.Slug]; idle != nil && idle.generation == rec.Editor.Generation {
				idle.samples[service] = output.buffer.String()
			}
			m.mu.Unlock()
		}
	}
}

func (m *Manager) checkEditorIdle(ctx context.Context, now func() time.Time) {
	m.mu.Lock()
	var records []record
	for slug, idle := range m.editorIdle {
		rec, err := m.lifecycleRecord(slug)
		if err != nil {
			slog.Error("read idle editor", "site", slug, "error", err)
			continue
		}
		if rec.Editor.Generation != idle.generation || !editorOpen(rec) {
			delete(m.editorIdle, slug)
			continue
		}
		records = append(records, rec)
	}
	m.mu.Unlock()
	for _, rec := range records {
		if ctx.Err() != nil {
			return
		}
		operation, err := m.emergency.begin(ctx, rec.Slug)
		if err != nil {
			continue
		}
		samples, err := m.editorActivitySamples(operation.ctx, rec)
		if err != nil {
			slog.Warn("observe editor activity", "site", rec.Slug, "error", err)
		}
		m.mu.Lock()
		idle := m.editorIdle[rec.Slug]
		if idle == nil || idle.generation != rec.Editor.Generation {
			m.mu.Unlock()
			m.emergency.finish(operation)
			continue
		}
		at := now()
		for channel, sample := range samples {
			if previous, ok := idle.samples[channel]; ok && previous != sample {
				// Samples cover the interval since our preceding probe. Permit
				// activity in that interval even if this probe ran just late.
				if rec.Editor.State == "ready" || rec.Editor.State == "starting" {
					idle.expires, idle.warned = at.Add(editorIdleTimeout), false
				}
			}
			idle.samples[channel] = sample
		}
		expired := !at.Before(idle.expires)
		warn := !expired && !idle.warned && !at.Before(idle.expires.Add(-editorIdleWarning))
		if warn {
			idle.warned = true
		}
		statusScript := editorIdleStatusScript(rec, idle, at)
		m.mu.Unlock()
		m.publishEditorIdle(operation.ctx, rec, statusScript, samples, warn)
		m.emergency.finish(operation)
		if expired {
			if _, err := m.stopThemeEditor(rec.Slug, rec.Editor.Generation, at); err != nil {
				slog.Error("close idle theme editor; retrying", "site", rec.Slug, "error", err)
			}
		}
	}
}
