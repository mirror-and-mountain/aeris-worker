package sites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
)

func (m *Manager) verifyUpgradeCompose(ctx context.Context, rec record) error {
	runner, ok := m.runner.(splitRunner)
	if !ok || rec.Runtime == nil || !validRuntimeDatabaseDirectory(rec.DatabaseDirectory) {
		return errors.New("runtime upgrade Compose verification is unavailable")
	}
	output := &boundedOutput{limit: 1 << 20}
	args := m.siteComposeArgs(rec, "config", "--format", "json")
	if err := runner.RunSplit(ctx, m.engine, args, m.environment(rec, Request{}), output, io.Discard); err != nil {
		return fmt.Errorf("render runtime upgrade Compose configuration: %w", err)
	}
	var config struct {
		Services map[string]struct {
			Image   string `json:"image"`
			Volumes []struct {
				Type   string `json:"type"`
				Source string `json:"source"`
				Target string `json:"target"`
			} `json:"volumes"`
		} `json:"services"`
	}
	if err := json.Unmarshal(output.buffer.Bytes(), &config); err != nil {
		return errors.New("runtime upgrade Compose configuration is invalid")
	}
	database, exists := config.Services["mariadb"]
	if !exists || database.Image != rec.Runtime.Release.Manifest.Images["mariadb"] {
		return errors.New("runtime upgrade Compose configuration selects a different MariaDB image")
	}
	path := filepath.Join(m.root, rec.Slug, rec.DatabaseDirectory)
	if len(database.Volumes) != 1 {
		return errors.New("runtime upgrade Compose configuration has an ambiguous database mount")
	}
	mount := database.Volumes[0]
	if filepath.Clean(mount.Target) != "/var/lib/mysql" || mount.Type != "bind" || mount.Source != path {
		return errors.New("runtime upgrade Compose configuration selects a different database directory")
	}
	return nil
}
