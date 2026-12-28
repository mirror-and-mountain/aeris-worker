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
				Type     string `json:"type"`
				Source   string `json:"source"`
				Target   string `json:"target"`
				ReadOnly bool   `json:"read_only"`
			} `json:"volumes"`
		} `json:"services"`
	}
	if err := json.Unmarshal(output.buffer.Bytes(), &config); err != nil {
		return errors.New("runtime upgrade Compose configuration is invalid")
	}
	database, exists := config.Services[databaseService]
	if !exists || database.Image != rec.Runtime.Release.Manifest.Images["mariadb"] {
		return errors.New("runtime upgrade Compose configuration selects a different MariaDB image")
	}
	path := filepath.Join(m.root, rec.Slug, rec.DatabaseDirectory)
	var databaseMount, resolverMount bool
	for _, mount := range database.Volumes {
		switch {
		case mount.Target == "/var/lib/mysql" && mount.Type == "bind" && mount.Source == path && !mount.ReadOnly && !databaseMount:
			databaseMount = true
		case rec.DNSProxyEnabled && mount.Target == "/etc/resolv.conf" && mount.Type == "bind" &&
			mount.Source == filepath.Join(m.root, rec.Slug, "dns.resolv.conf") && mount.ReadOnly && !resolverMount:
			resolverMount = true
		default:
			return errors.New("runtime upgrade Compose configuration has an ambiguous or unexpected database mount")
		}
	}
	if !databaseMount || (rec.DNSProxyEnabled && !resolverMount) {
		return errors.New("runtime upgrade Compose configuration is missing a required database or DNS mount")
	}
	return nil
}
