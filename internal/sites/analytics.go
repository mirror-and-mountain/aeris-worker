package sites

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
)

var (
	analyticsWebsiteIDPattern  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	analyticsScriptPathPattern = regexp.MustCompile(`^/[A-Za-z0-9._~/-]{1,200}$`)
)

// Analytics identifies the tracker a production environment loads. Both
// fields are empty when analytics is disabled.
type Analytics struct {
	ScriptURL string `json:"script_url"`
	WebsiteID string `json:"website_id"`
}

// Enabled reports whether the environment has a tracker configured.
func (a Analytics) Enabled() bool {
	return a.ScriptURL != "" && a.WebsiteID != ""
}

// Validate accepts an empty (disabled) configuration or an HTTPS tracker URL
// without credentials, query or fragment plus a lowercase website UUID.
func (a Analytics) Validate() error {
	if a.ScriptURL == "" && a.WebsiteID == "" {
		return nil
	}
	if !analyticsWebsiteIDPattern.MatchString(a.WebsiteID) {
		return fmt.Errorf("%w: analytics website ID must be a lowercase UUID", ErrInvalid)
	}
	parsed, err := url.Parse(a.ScriptURL)
	if err != nil || len(a.ScriptURL) > 512 || parsed.Scheme != "https" || parsed.User != nil || parsed.RawQuery != "" ||
		parsed.Fragment != "" || strings.Contains(a.ScriptURL, "#") || parsed.Port() != "" ||
		!analyticsScriptPathPattern.MatchString(parsed.EscapedPath()) || strings.Contains(parsed.Path, "..") {
		return fmt.Errorf("%w: analytics script URL must be an HTTPS URL without a port, query or fragment", ErrInvalid)
	}
	host := parsed.Hostname()
	if len(host) > 253 || !gitHostPattern.MatchString(host) || net.ParseIP(host) != nil {
		return fmt.Errorf("%w: analytics script URL host is invalid", ErrInvalid)
	}
	return nil
}

// UpdateAnalytics records a production environment's tracker and recreates a
// ready app container so the new environment takes effect. Stopped
// environments pick it up the next time they start.
func (m *Manager) UpdateAnalytics(slug string, analytics Analytics) (Site, error) {
	if err := analytics.Validate(); err != nil {
		return Site{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return Site{}, err
	}
	if rec.Environment != "production" || rec.Demo != nil {
		return Site{}, fmt.Errorf("%w: analytics is only available for production environments", ErrConflict)
	}
	if err := m.syncConflictLocked(rec); err != nil {
		return Site{}, err
	}
	current := Analytics{}
	if rec.Analytics != nil {
		current = *rec.Analytics
	}
	if current == analytics {
		return m.siteWithReservationLocked(rec)
	}
	switch rec.Status {
	case "ready", "stopped", "removed", "failed":
	default:
		return Site{}, fmt.Errorf("%w: wait for the current environment operation to finish", ErrConflict)
	}
	previous := rec.Analytics
	rec.Analytics = nil
	if analytics.Enabled() {
		next := analytics
		rec.Analytics = &next
	}
	if rec.Status != "ready" {
		if err := m.writeRecord(rec); err != nil {
			return Site{}, err
		}
		return m.siteWithReservationLocked(rec)
	}
	rec.Status, rec.Operation, rec.Error = "operating", "analytics", ""
	if err := m.writeRecord(rec); err != nil {
		return Site{}, err
	}
	if err := m.runLifecycle(rec, runtimeServices(rec, "up", "-d", "--no-deps", "--force-recreate")); err != nil {
		return Site{}, m.analyticsFailure(rec, previous, err)
	}
	if err := m.checkReady(m.ctx, rec); err != nil {
		return Site{}, m.analyticsFailure(rec, previous, err)
	}
	rec.Status, rec.Operation = "ready", ""
	if err := m.writeRecord(rec); err != nil {
		return Site{}, err
	}
	return m.siteWithReservationLocked(rec)
}

// analyticsFailure restores the previous tracker and app container so a
// failed change does not leave production half-configured.
func (m *Manager) analyticsFailure(rec record, previous *Analytics, cause error) error {
	rec.Analytics = previous
	restoreErr := m.runLifecycle(rec, runtimeServices(rec, "up", "-d", "--no-deps", "--force-recreate"))
	if restoreErr == nil {
		restoreErr = m.checkReady(m.ctx, rec)
	}
	if restoreErr == nil {
		rec.Status, rec.Operation, rec.Error = "ready", "", ""
	} else {
		rec.Status, rec.Operation, rec.Error = "failed", "", "analytics update failed and the previous app container could not be restored"
	}
	return errors.Join(fmt.Errorf("apply analytics: %w", cause), restoreErr, m.writeRecord(rec))
}

// analyticsEnvironment returns the tracker variables for the app container;
// they are only set for non-demo production environments.
func analyticsEnvironment(rec record) (string, string) {
	if rec.Environment != "production" || rec.Demo != nil || rec.Analytics == nil || !rec.Analytics.Enabled() {
		return "", ""
	}
	return rec.Analytics.ScriptURL, rec.Analytics.WebsiteID
}
