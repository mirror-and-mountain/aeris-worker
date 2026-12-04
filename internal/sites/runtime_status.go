package sites

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"
)

type runtimeContainer struct {
	Service string
	State   string
	Health  string
}

// observeRuntimeLocked reconciles settled lifecycle records without clearing
// failed operations or interpreting a snapshot taken during a worker mutation.
func (m *Manager) observeRuntimeLocked(rec record) (Site, error) {
	if rec.Status != "ready" && rec.Status != "stopped" && rec.Status != "removed" {
		return rec.Site, nil
	}
	if !ownedProjectName(rec.Project, rec.Slug) {
		return Site{}, errors.New("invalid site runtime ownership")
	}
	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
	defer cancel()
	args := []string{"compose", "-p", rec.Project, "-f", filepath.Join(m.templates, "compose.yaml"), "-f", filepath.Join(m.templates, "compose.dev.yaml")}
	if rec.SyncNetwork != "" {
		args = append(args, "-f", filepath.Join(m.templates, "compose.sync.yaml"))
	}
	args = append(args, "ps", "--all", "--format", "json")
	var output bytes.Buffer
	var runErr error
	if runner, ok := m.runner.(splitRunner); ok {
		runErr = runner.RunSplit(ctx, m.engine, args, m.environment(rec, Request{}), &output, io.Discard)
	} else {
		runErr = m.runner.Run(ctx, m.engine, args, m.environment(rec, Request{}), &output)
	}
	if runErr != nil {
		return Site{}, fmt.Errorf("inspect site %s runtime: %w", rec.Slug, runErr)
	}
	containers, err := decodeRuntimeContainers(output.Bytes())
	if err != nil {
		return Site{}, fmt.Errorf("decode site %s runtime: %w", rec.Slug, err)
	}
	required := map[string]bool{"wordpress": false, "mariadb": false, "dev-tools": false}
	active, found, unhealthy := false, false, false
	for _, container := range containers {
		if _, ok := required[container.Service]; !ok {
			continue
		}
		found = true
		state := strings.ToLower(container.State)
		if state != "exited" && state != "stopped" && state != "created" && state != "dead" && state != "removed" {
			active = true
		}
		healthy := state == "running" && (container.Health == "" || container.Health == "healthy")
		required[container.Service] = healthy
		if !healthy {
			unhealthy = true
		}
	}
	site := rec.Site
	switch {
	case !found:
		site.Status = "removed"
	case !active:
		site.Status = "stopped"
	case !unhealthy && required["wordpress"] && required["mariadb"] && required["dev-tools"]:
		site.Status = "ready"
	default:
		site.Status = "failed"
		site.Error = "Some site containers are unavailable or unhealthy. Inspect the site before continuing."
		return site, nil
	}
	site.Error = ""
	if site.Status != rec.Status || rec.Error != "" {
		rec.Site = site
		if err := m.writeRecord(rec); err != nil {
			return Site{}, err
		}
	}
	return site, nil
}

// Compose providers return either a JSON array or one JSON object per line.
func decodeRuntimeContainers(data []byte) ([]runtimeContainer, error) {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil, nil
	}
	var containers []runtimeContainer
	if data[0] == '[' {
		if err := json.Unmarshal(data, &containers); err != nil {
			return nil, err
		}
	} else {
		decoder := json.NewDecoder(bytes.NewReader(data))
		for {
			var container runtimeContainer
			if err := decoder.Decode(&container); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return nil, err
			}
			containers = append(containers, container)
		}
	}
	for _, container := range containers {
		if container.Service == "" || container.State == "" {
			return nil, errors.New("container service and state are required")
		}
	}
	return containers, nil
}
