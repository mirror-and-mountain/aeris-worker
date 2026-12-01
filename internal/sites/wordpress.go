package sites

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// RefreshWordPressInformation reads live WordPress details without changing the site identifier.
func (m *Manager) RefreshWordPressInformation(slug string) (Site, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return Site{}, err
	}
	if rec.Status != "ready" {
		return Site{}, fmt.Errorf("%w: site must be running to refresh WordPress details", ErrConflict)
	}

	ctx, cancel := context.WithTimeout(m.ctx, 8*time.Second)
	defer cancel()
	args := []string{"compose", "-p", rec.Project, "-f", filepath.Join(m.templates, "compose.yaml"),
		"exec", "-T", "wordpress", "wp", "--path=/var/www/html/public", "eval",
		`echo wp_json_encode(["title" => get_option("blogname"), "url" => get_option("home")]);`,
		"--skip-plugins", "--skip-themes", "--no-color"}
	output := &boundedOutput{limit: 4096}
	if err := m.runner.Run(ctx, m.engine, args, m.environment(rec, Request{}), output); err != nil {
		return Site{}, fmt.Errorf("read WordPress information: %w", err)
	}
	var information struct {
		Title string `json:"title"`
		URL   string `json:"url"`
	}
	if err := json.Unmarshal(output.buffer.Bytes(), &information); err != nil {
		return Site{}, errors.New("WordPress returned invalid site information")
	}
	title, url := information.Title, strings.TrimRight(information.URL, "/")
	if strings.TrimSpace(title) == "" || len(title) > 160 || strings.ContainsAny(title, "\r\n") ||
		(url != fmt.Sprintf("http://localhost:%d", rec.Port) && !validPublicURL(url)) {
		return Site{}, errors.New("WordPress returned an invalid site title or URL")
	}
	if rec.ManagedIngress && url != rec.URL {
		return Site{}, fmt.Errorf("%w: release managed ingress before changing the site URL", ErrConflict)
	}
	rec.Title = title
	rec.URL = url
	if err := m.writeRecord(rec); err != nil {
		return Site{}, err
	}
	return rec.Site, nil
}

type boundedOutput struct {
	buffer bytes.Buffer
	limit  int
}

func (w *boundedOutput) Write(p []byte) (int, error) {
	if len(p) > w.limit-w.buffer.Len() {
		return 0, errors.New("WordPress command output exceeded limit")
	}
	return w.buffer.Write(p)
}
