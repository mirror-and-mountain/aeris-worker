package sites

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

// Deadline updates must hold the emergency registry mutex so expiry cannot
// fence a demo after a concurrent readiness transition changed its deadline.
type demoRecord struct {
	ProvisionDeadline time.Time  `json:"provision_deadline"`
	LifetimeSeconds   int64      `json:"lifetime_seconds"`
	StartedAt         *time.Time `json:"started_at,omitempty"`
	ExpiresAt         *time.Time `json:"expires_at,omitempty"`
	DataDestroyed     bool       `json:"data_destroyed,omitempty"`
}

// Start the ready lifetime once, then apply the same clock to the PHP containers.
func (m *Manager) activateDemoClock(ctx context.Context, slug string) error {
	m.mu.Lock()
	m.emergency.mu.Lock()
	rec, err := m.lifecycleRecord(slug)
	if err == nil {
		now := time.Now().UTC()
		if ctx.Err() != nil || rec.Demo == nil || rec.demoExpired(now) || rec.Demo.LifetimeSeconds <= 0 {
			err = errors.New("demo provisioning deadline elapsed or lifetime is invalid")
		} else if rec.Demo.StartedAt == nil && rec.Demo.ExpiresAt == nil {
			expires := now.Add(time.Duration(rec.Demo.LifetimeSeconds) * time.Second)
			rec.Demo.StartedAt, rec.Demo.ExpiresAt = &now, &expires
			err = m.writeRecord(rec)
		} else {
			err = errors.New("demo lifetime has already started")
		}
	}
	m.emergency.mu.Unlock()
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if err := m.runLifecycleContext(ctx, rec, runtimeServices(rec, "up", "-d", "--no-deps", "--force-recreate")); err != nil {
		return fmt.Errorf("apply demo countdown metadata: %w", err)
	}
	return m.checkReady(ctx, rec)
}

func (rec record) demoExpired(now time.Time) bool {
	if rec.Demo == nil {
		return false
	}
	deadline := rec.Demo.ProvisionDeadline
	if rec.Demo.ExpiresAt != nil {
		deadline = *rec.Demo.ExpiresAt
	}
	return deadline.IsZero() || !now.Before(deadline)
}

func (m *Manager) startDemoExpiryMonitor() {
	ctx, cancel := context.WithCancel(m.ctx)
	m.demoCancel, m.demoDone = cancel, make(chan struct{})
	go func() {
		defer close(m.demoDone)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		m.checkDemoExpiries(ctx, time.Now())
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				m.checkDemoExpiries(ctx, now)
			}
		}
	}()
}

func (m *Manager) checkDemoExpiries(ctx context.Context, now time.Time) {
	entries, err := os.ReadDir(m.root)
	if err != nil {
		slog.Error("Cannot enumerate demo sites for expiry", "error", err)
		return
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		if !entry.IsDir() || !slugPattern.MatchString(entry.Name()) {
			continue
		}
		rec, err := m.emergencyStopRecord(entry.Name())
		if errors.Is(err, ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			slog.Error("Cannot inspect site for demo expiry", "site", entry.Name(), "error", err)
			continue
		}
		if !rec.demoExpired(now) || rec.Status == "purging" || rec.Demo.DataDestroyed {
			continue
		}
		if !rec.ConfirmedStopped || (rec.Status != "stopped" && rec.Status != "removed" && rec.Status != "purge_failed") {
			if err := m.expireDemo(rec.Slug); err != nil {
				if !errors.Is(err, ErrNotFound) {
					slog.Error("Cannot confirm demo expiry; it remains fenced for retry", "site", rec.Slug, "error", err)
				}
				continue
			}
		}
		if err := m.destroyExpiredDemoData(ctx, rec.Slug); err != nil && !errors.Is(err, ErrNotFound) {
			slog.Error("Cannot destroy expired demo data; cleanup will retry", "site", rec.Slug, "error", err)
		}
	}
}

func (m *Manager) expireDemo(slug string) error {
	stopErr := m.emergencyStop(slug, slug, true)
	proof, inspectErr := m.InspectEmergency(slug)
	if inspectErr != nil {
		return errors.Join(stopErr, inspectErr)
	}
	if err := m.releaseEmergency(slug, proof, true); err != nil {
		return errors.Join(stopErr, fmt.Errorf("release expiry cleanup fence: %w", err))
	}
	return nil
}

func (m *Manager) destroyExpiredDemoData(ctx context.Context, slug string) error {
	operation, err := m.emergency.begin(ctx, slug)
	if err != nil {
		return err
	}
	defer m.emergency.finish(operation)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := operation.ctx.Err(); err != nil {
		return err
	}
	m.emergency.mu.Lock()
	for active := range m.emergency.active {
		if active != operation {
			if _, ok := active.slugs[slug]; ok {
				m.emergency.mu.Unlock()
				return errors.New("expired demo still has an active operation")
			}
		}
	}
	m.emergency.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return err
	}
	if !rec.demoExpired(time.Now()) || !rec.ConfirmedStopped ||
		(rec.Status != "stopped" && rec.Status != "removed" && rec.Status != "purge_failed") ||
		!ownedProjectName(rec.Project, slug) || rec.SourceSiteSlug != "" ||
		rec.RuntimeUpgradeID != "" || rec.DatabaseDirectory != "" || len(rec.RetainedDatabases) != 0 {
		return errors.New("expired demo ownership or stopped state is unconfirmed")
	}
	if rec.Demo.DataDestroyed {
		return nil
	}
	if rec.Resources.DiskMB > 0 {
		if m.quota == nil || rec.QuotaProjectID == 0 || rec.QuotaState != "active" {
			return errors.New("expired demo disk quota ownership is unconfirmed")
		}
		if err := m.quota.verify(rec.QuotaProjectID, rec.Resources.DiskMB, m.quotaDirectories(rec)); err != nil {
			return fmt.Errorf("verify expired demo disk quota: %w", err)
		}
	}
	sites, err := m.listLocked()
	if err != nil {
		return err
	}
	for _, site := range sites {
		if site.SourceSiteSlug == slug {
			return errors.New("expired demo has dependent environments")
		}
	}
	var directories []string
	for _, name := range []string{"files", "database", "editor-home", "ssh-home"} {
		dir := filepath.Join(m.root, slug, name)
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect expired demo %s directory: %w", name, err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("expired demo %s directory is unsafe", name)
		}
		directories = append(directories, dir)
	}
	if err := m.stopProjectContainers(operation.ctx, rec.Project); err != nil {
		return err
	}
	if err := m.runLifecycleContext(operation.ctx, rec, []string{"down", "--volumes", "--remove-orphans"}); err != nil {
		return err
	}
	for _, dir := range directories {
		if err := operation.ctx.Err(); err != nil {
			return err
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := operation.ctx.Err(); err != nil {
				return err
			}
			if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
				return fmt.Errorf("remove expired demo %s data: %w", filepath.Base(dir), err)
			}
		}
	}
	if err := operation.ctx.Err(); err != nil {
		return err
	}
	rec.Status, rec.Error, rec.ConfirmedStopped = "removed", "", true
	rec.Demo.DataDestroyed = true
	return m.writeRecord(rec)
}
