package sites

import (
	"fmt"
	"net/url"
)

func (m *Manager) ReleaseManagedIngress(slug, hostname string, confirmed bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return err
	}
	boundHostname, err := managedIngressHostname(rec)
	if err != nil || hostname == "" || boundHostname != hostname || !confirmed {
		return fmt.Errorf("%w: confirm removal of the exact site hostname", ErrInvalid)
	}
	if !rec.ManagedIngress {
		return nil
	}
	if rec.Status == "provisioning" || rec.Status == "operating" || rec.Status == "purging" {
		return fmt.Errorf("%w: site operation in progress", ErrConflict)
	}
	rec.ManagedIngressHostname = boundHostname
	rec.ManagedIngress = false
	return m.writeRecord(rec)
}

func managedIngressHostname(rec record) (string, error) {
	if rec.ManagedIngressHostname != "" {
		if !validPublicURL("https://" + rec.ManagedIngressHostname) {
			return "", fmt.Errorf("invalid managed ingress hostname")
		}
		return rec.ManagedIngressHostname, nil
	}
	parsed, err := url.Parse(rec.URL)
	if err != nil || parsed.Scheme != "https" || !validPublicURL(rec.URL) {
		return "", fmt.Errorf("invalid managed ingress URL")
	}
	return parsed.Hostname(), nil
}
