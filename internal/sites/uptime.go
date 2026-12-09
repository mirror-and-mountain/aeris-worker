package sites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

const uptimeInterval = time.Minute
const uptimeFailureThreshold = 3
const uptimeHistoryLimit = 100

type UptimeRequest struct {
	Enabled     *bool  `json:"enabled"`
	Token       string `json:"token"`
	ExpectedURL string `json:"expected_url"`
}

type UptimeTransition struct {
	Sequence uint64    `json:"sequence"`
	State    string    `json:"state"`
	At       time.Time `json:"at"`
}

type UptimeStatus struct {
	Enabled             bool               `json:"enabled"`
	Token               string             `json:"token,omitempty"`
	State               string             `json:"state"`
	ConsecutiveFailures int                `json:"consecutive_failures"`
	CheckedAt           *time.Time         `json:"checked_at"`
	Sequence            uint64             `json:"sequence"`
	Transitions         []UptimeTransition `json:"transitions"`
}

type uptimeRecord struct {
	UptimeStatus
	Outage               bool `json:"outage"`
	IntentionallyStopped bool `json:"intentionally_stopped"`
}

// ConfigureUptime is idempotent for a portal preference revision; it never
// accepts a probe URL or follows redirects away from the owned application.
func (m *Manager) ConfigureUptime(slug string, req UptimeRequest) (UptimeStatus, error) {
	if req.Enabled == nil || !operationIDPattern.MatchString(req.Token) {
		return UptimeStatus{}, ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return UptimeStatus{}, err
	}
	if req.ExpectedURL != rec.URL {
		return UptimeStatus{}, fmt.Errorf("%w: environment address changed", ErrConflict)
	}
	current, err := m.readUptimeLocked(slug)
	if err != nil {
		return UptimeStatus{}, err
	}
	if current.Token == req.Token {
		if current.Enabled != *req.Enabled {
			return UptimeStatus{}, fmt.Errorf("%w: monitoring revision already used", ErrConflict)
		}
		return current.UptimeStatus, nil
	}
	current = uptimeRecord{UptimeStatus: UptimeStatus{
		Enabled: *req.Enabled, Token: req.Token, State: "disabled", Transitions: []UptimeTransition{},
	}, IntentionallyStopped: rec.Status == "stopped" || rec.Status == "removed"}
	if current.Enabled {
		current.State = "waiting"
		if current.IntentionallyStopped {
			current.State = "paused"
		}
	}
	if err := m.writeUptimeLocked(slug, current); err != nil {
		return UptimeStatus{}, err
	}
	return current.UptimeStatus, nil
}

func (m *Manager) readUptimeLocked(slug string) (uptimeRecord, error) {
	var state uptimeRecord
	path := filepath.Join(m.root, slug, "uptime.json")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return uptimeRecord{UptimeStatus: UptimeStatus{State: "disabled", Transitions: []UptimeTransition{}}}, nil
	}
	if err != nil {
		return state, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 64<<10 {
		return state, errors.New("invalid private uptime record")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return state, fmt.Errorf("decode uptime record: %w", err)
	}
	if !operationIDPattern.MatchString(state.Token) || len(state.Transitions) > uptimeHistoryLimit ||
		state.ConsecutiveFailures < 0 || state.ConsecutiveFailures > uptimeFailureThreshold {
		return state, errors.New("invalid uptime metadata")
	}
	return state, nil
}

func (m *Manager) writeUptimeLocked(slug string, state uptimeRecord) error {
	return writePrivateJSON(filepath.Join(m.root, slug), "uptime.json", state)
}

func (m *Manager) withUptimeLocked(site Site, err error) (Site, error) {
	if err != nil {
		return Site{}, err
	}
	state, err := m.readUptimeLocked(site.Slug)
	if err != nil {
		return Site{}, err
	}
	site.Uptime = &state.UptimeStatus
	return site, nil
}

func (m *Manager) setUptimeStoppedLocked(slug string, stopped bool) error {
	state, err := m.readUptimeLocked(slug)
	if err != nil || state.Token == "" {
		return err
	}
	state.IntentionallyStopped = stopped
	state.ConsecutiveFailures, state.CheckedAt = 0, nil
	if state.Enabled {
		state.State = "waiting"
		if stopped {
			state.State = "paused"
		}
	}
	return m.writeUptimeLocked(slug, state)
}

func (m *Manager) startUptimeMonitor() {
	ctx, cancel := context.WithCancel(m.ctx)
	m.uptimeCancel, m.uptimeDone = cancel, make(chan struct{})
	go func() {
		defer close(m.uptimeDone)
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.checkUptime(ctx, time.Now)
			}
		}
	}()
}

func (m *Manager) checkUptime(ctx context.Context, now func() time.Time) {
	m.mu.Lock()
	sites, err := m.listLocked()
	m.mu.Unlock()
	if err != nil {
		slog.Error("Cannot enumerate environments for down detection", "error", err)
		return
	}
	for _, site := range sites {
		if ctx.Err() != nil {
			return
		}
		if err := m.checkSiteUptime(ctx, site.Slug, now().UTC()); err != nil && !errors.Is(err, ErrNotFound) {
			slog.Error("Environment down detection failed", "site", site.Slug, "error", err)
		}
	}
}

func (m *Manager) uptimeMaintenanceLocked(rec record, state uptimeRecord) (bool, uint64, error) {
	busy, revision, err := m.emergency.monitoringSnapshot(rec.Slug, groupRoot(rec))
	_, syncing := m.syncRuns[groupRoot(rec)]
	return busy || syncing || state.IntentionallyStopped || rec.RuntimeUpgradeID != "" || rec.Status == "provisioning" ||
		rec.Status == "operating" || rec.Status == "purging" || rec.Status == "purge_failed", revision, err
}

func (m *Manager) checkSiteUptime(ctx context.Context, slug string, at time.Time) error {
	m.mu.Lock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	state, err := m.readUptimeLocked(slug)
	if err != nil || !state.Enabled || (state.CheckedAt != nil && at.Before(state.CheckedAt.Add(uptimeInterval))) {
		m.mu.Unlock()
		return err
	}
	paused, revision, err := m.uptimeMaintenanceLocked(rec, state)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	if paused {
		state.State, state.ConsecutiveFailures, state.CheckedAt = "paused", 0, &at
		err = m.writeUptimeLocked(slug, state)
		m.mu.Unlock()
		return err
	}
	m.mu.Unlock()

	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	probeErr := m.probeUptime(probeCtx, rec)
	cancel()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current, err := m.lifecycleRecord(slug)
	if err != nil {
		return err
	}
	latest, err := m.readUptimeLocked(slug)
	if err != nil {
		return err
	}
	paused, currentRevision, err := m.uptimeMaintenanceLocked(current, latest)
	if err != nil {
		return err
	}
	// Discard samples overlapping any operation, configuration or address change.
	if !latest.Enabled || latest.Token != state.Token || paused || revision != currentRevision ||
		current.Port != rec.Port || current.URL != rec.URL || current.Status != rec.Status ||
		(latest.CheckedAt != nil && !latest.CheckedAt.Before(at)) {
		return nil
	}
	state = latest
	state.CheckedAt = &at
	transition := ""
	if probeErr == nil {
		state.State, state.ConsecutiveFailures = "up", 0
		if state.Outage {
			transition, state.Outage = "up", false
		}
	} else {
		state.ConsecutiveFailures = min(uptimeFailureThreshold, state.ConsecutiveFailures+1)
		state.State = "degraded"
		if state.Outage || state.ConsecutiveFailures >= uptimeFailureThreshold {
			state.State = "down"
			if !state.Outage {
				transition, state.Outage = "down", true
			}
		}
	}
	if transition != "" {
		state.Sequence++
		state.Transitions = append(state.Transitions, UptimeTransition{Sequence: state.Sequence, State: transition, At: at})
		if len(state.Transitions) > uptimeHistoryLimit {
			state.Transitions = state.Transitions[len(state.Transitions)-uptimeHistoryLimit:]
		}
	}
	if err := m.writeUptimeLocked(slug, state); err != nil {
		return err
	}
	if transition != "" {
		slog.Info("Environment availability changed", "site", slug, "state", transition)
	}
	return nil
}
