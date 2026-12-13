package sites

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

type ThemeEditorOrigin struct {
	Origin string `json:"origin"`
	Port   int    `json:"port"`
}

func parseBrowserOrigin(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil ||
		u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || strings.Contains(raw, "#") || strings.HasSuffix(u.Host, ":") ||
		!validEditorSSHHost(u.Hostname()) {
		return nil, fmt.Errorf("%w: origin must be an exact HTTPS origin", ErrInvalid)
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("%w: invalid origin port", ErrInvalid)
		}
	}
	u.Host = strings.ToLower(u.Host)
	if u.Port() == "443" {
		u.Host = u.Hostname()
		if strings.Contains(u.Host, ":") {
			u.Host = "[" + u.Host + "]"
		}
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil && (ip.IsUnspecified() || ip.IsMulticast()) {
		return nil, fmt.Errorf("%w: invalid origin host", ErrInvalid)
	}
	return u, nil
}

func (m *Manager) SetThemeEditorOrigin(slug, raw string) (ThemeEditorOrigin, error) {
	origin, err := parseBrowserOrigin(raw)
	if err != nil {
		return ThemeEditorOrigin{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return ThemeEditorOrigin{}, err
	}
	if rec.Environment != "development" {
		return ThemeEditorOrigin{}, fmt.Errorf("%w: browser origin requires development", ErrConflict)
	}
	if m.editor == nil {
		return ThemeEditorOrigin{}, fmt.Errorf("%w: browser gateway is unavailable", ErrConflict)
	}
	if rec.EditorOrigin != origin.String() && editorOpen(rec) {
		return ThemeEditorOrigin{}, fmt.Errorf("%w: close the browser editor before changing its origin", ErrConflict)
	}
	sites, err := m.listLocked()
	if err != nil {
		return ThemeEditorOrigin{}, err
	}
	for _, site := range sites {
		if site.Slug == slug {
			continue
		}
		other, err := m.readRecord(site.Slug)
		if err != nil {
			return ThemeEditorOrigin{}, err
		}
		if other.EditorOrigin == origin.String() {
			return ThemeEditorOrigin{}, fmt.Errorf("%w: browser origin is already assigned", ErrConflict)
		}
	}
	rec.EditorOrigin = origin.String()
	if err := m.writeRecord(rec); err != nil {
		return ThemeEditorOrigin{}, err
	}
	return ThemeEditorOrigin{Origin: rec.EditorOrigin, Port: m.editor.port}, nil
}
