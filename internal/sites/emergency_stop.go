package sites

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var emergencyContainerIDPattern = regexp.MustCompile(`^[a-f0-9]{12,64}$`)

func (m *Manager) emergencyStopRecord(slug string) (record, error) {
	if !slugPattern.MatchString(slug) {
		return record{}, ErrNotFound
	}
	info, err := os.Lstat(filepath.Join(m.root, slug))
	if err != nil {
		return record{}, fmt.Errorf("inspect site directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return record{}, errors.New("site directory is not a real directory")
	}
	rec, err := m.readRecordMetadata(slug)
	if err != nil {
		return record{}, err
	}
	if !ownedProjectName(rec.Project, slug) {
		return record{}, errors.New("site container ownership could not be confirmed")
	}
	return rec, nil
}

// TrackSiteRequest prevents a delayed HTTP mutation from starting after an
// emergency intent and lets a stop wait for in-flight handlers to return.
func (m *Manager) TrackSiteRequest(slug string) (func(), error) {
	op, err := m.emergency.begin(m.ctx, slug)
	if err != nil {
		return nil, err
	}
	rec, err := m.lifecycleRecord(slug)
	if err != nil && !errors.Is(err, ErrNotFound) {
		m.emergency.finish(op)
		return nil, err
	}
	if err == nil && rec.Demo != nil {
		m.emergency.finish(op)
		return nil, fmt.Errorf("%w: demo sites only permit cleanup", ErrConflict)
	}
	return func() { m.emergency.finish(op) }, nil
}

// TrackSiteCleanup allows owned ingress removal and deletion after demo expiry.
func (m *Manager) TrackSiteCleanup(slug string) (func(), error) {
	op, err := m.emergency.begin(m.ctx, slug)
	if err != nil {
		return nil, err
	}
	return func() { m.emergency.finish(op) }, nil
}

// EmergencyStop stops only containers labelled with this environment's
// worker-owned Compose project. Intent remains fenced for inspection.
func (m *Manager) EmergencyStop(slug, confirmation string) error {
	return m.emergencyStop(slug, confirmation, false)
}

func (m *Manager) emergencyStop(slug, confirmation string, expiry bool) error {
	if !slugPattern.MatchString(slug) || slug != confirmation {
		return ErrInvalid
	}
	if !m.emergency.stopMu.TryLock() {
		return errors.New("another emergency stop is in progress; outcome is unconfirmed")
	}
	defer m.emergency.stopMu.Unlock()
	m.emergency.mu.Lock()
	priorIntent, priorIntentErr := m.emergency.readIntent(slug)
	orphaned := m.emergency.orphaned[slug]
	m.emergency.mu.Unlock()
	if priorIntentErr != nil {
		return fmt.Errorf("inspect emergency intent; stop is unconfirmed: %w", priorIntentErr)
	}
	if expiry && priorIntent != nil && priorIntent.State != "released" && priorIntent.Purpose != "demo-expiry" {
		rec, err := m.emergencyStopRecord(slug)
		if err != nil || !ownedProjectName(rec.Project, slug) {
			return errors.Join(errors.New("existing emergency fence requires inspection"), err)
		}
		if !rec.demoExpired(time.Now()) {
			return fmt.Errorf("%w: demo deadline changed", ErrConflict)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return errors.Join(errors.New("existing emergency fence requires inspection"), m.stopProjectContainers(ctx, rec.Project))
	}
	purpose := ""
	var check func() error
	if expiry {
		purpose = "demo-expiry"
		check = func() error {
			rec, err := m.emergencyStopRecord(slug)
			if err != nil {
				return err
			}
			if !rec.demoExpired(time.Now()) {
				return fmt.Errorf("%w: demo deadline changed", ErrConflict)
			}
			return nil
		}
	}
	done, err := m.emergency.requestForPurpose(purpose, check, slug)
	if err != nil {
		return fmt.Errorf("emergency intent could not be persisted; outcome unconfirmed: %w", err)
	}
	rec, err := m.emergencyStopRecord(slug)
	if err != nil {
		return fmt.Errorf("cancellation was requested, but site ownership cannot yet be confirmed; inspect worker before recovery: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if !ownedProjectName(rec.Project, slug) {
		return errors.New("site container ownership could not be confirmed")
	}
	// Stop known containers immediately: a blocked handler must not prevent
	// signalling its containers. A second inspection follows after jobs exit.
	initialStopErr := m.stopProjectContainers(ctx, rec.Project)
	for _, finished := range done {
		select {
		case <-finished:
		case <-ctx.Done():
			return errors.Join(errors.New("operations are still active; stop is unconfirmed and inspection is required"), initialStopErr)
		}
	}
	for !m.mu.TryLock() {
		select {
		case <-ctx.Done():
			return errors.Join(errors.New("worker activity is still holding the operation lock; stop is unconfirmed"), initialStopErr)
		case <-time.After(20 * time.Millisecond):
		}
	}
	defer m.mu.Unlock()
	rec, err = m.emergencyStopRecord(slug)
	if err != nil {
		return fmt.Errorf("inspect site ownership; stop is unconfirmed: %w", err)
	}
	if !ownedProjectName(rec.Project, slug) {
		return errors.New("site container ownership could not be confirmed")
	}
	if rec.Status == "purging" || rec.Status == "purge_failed" {
		return errors.New("an interrupted deletion requires inspection; container and data state are unconfirmed")
	}
	rec.Status, rec.ConfirmedStopped = "failed", false
	rec.Error = "Emergency stop requested; inspect site data and operation state before recovery."
	if err := m.writeRecord(rec); err != nil {
		return fmt.Errorf("persist inspection fence; stop is unconfirmed: %w", err)
	}
	if err := m.stopProjectContainers(ctx, rec.Project); err != nil {
		return errors.Join(err, initialStopErr)
	}
	if len(done) != 0 || orphaned || (priorIntent != nil && priorIntent.State != "released") {
		return errors.New("containers were stopped, but interrupted work may still be active; inspect worker and data before recovery")
	}
	return nil
}

func (m *Manager) stopProjectContainers(ctx context.Context, projectName string) error {
	ids, err := m.runningProjectContainers(ctx, projectName)
	if err != nil {
		return fmt.Errorf("inspect owned containers; stop is unconfirmed: %w", err)
	}
	for _, id := range ids {
		project := &boundedOutput{limit: 1024}
		if err := m.runner.Run(ctx, m.engine, []string{"inspect", "--format", `{{index .Config.Labels "com.docker.compose.project"}}`, id}, nil, project); err != nil || strings.TrimSpace(project.buffer.String()) != projectName {
			return errors.Join(errors.New("container ownership could not be confirmed; stop is incomplete"), err)
		}
		if err := m.runner.Run(ctx, m.engine, []string{"stop", "--time", "5", id}, nil, io.Discard); err != nil {
			return fmt.Errorf("stop owned container; stop is incomplete: %w", err)
		}
	}
	remaining, err := m.runningProjectContainers(ctx, projectName)
	if err != nil || len(remaining) != 0 {
		return errors.Join(errors.New("owned containers could not be confirmed stopped"), err)
	}
	return nil
}

func (m *Manager) runningProjectContainers(ctx context.Context, project string) ([]string, error) {
	output := &boundedOutput{limit: 1 << 20}
	if err := m.runner.Run(ctx, m.engine, []string{"ps", "--filter", "label=com.docker.compose.project=" + project, "--format", "{{.ID}}"}, nil, output); err != nil {
		return nil, err
	}
	ids := strings.Fields(output.buffer.String())
	for _, id := range ids {
		if !emergencyContainerIDPattern.MatchString(id) {
			return nil, errors.New("container engine returned an invalid container identity")
		}
	}
	return ids, nil
}
