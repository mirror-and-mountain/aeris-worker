package sites

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"
)

// Deadline updates must hold the emergency registry mutex so expiry cannot
// fence a demo after a concurrent readiness transition changed its deadline.
type demoRecord struct {
	ProvisionDeadline time.Time  `json:"provision_deadline"`
	ExpiresAt         *time.Time `json:"expires_at,omitempty"`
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
		rec, err := m.emergencyRecord(entry.Name())
		if errors.Is(err, ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			slog.Error("Cannot inspect site for demo expiry", "site", entry.Name(), "error", err)
			continue
		}
		if !rec.demoExpired(now) || rec.Status == "purging" ||
			(rec.ConfirmedStopped && (rec.Status == "stopped" || rec.Status == "removed" || rec.Status == "purge_failed")) {
			continue
		}
		if err := m.expireDemo(rec.Slug); err != nil && !errors.Is(err, ErrNotFound) {
			slog.Error("Cannot confirm demo expiry; it remains fenced for retry", "site", rec.Slug, "error", err)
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
