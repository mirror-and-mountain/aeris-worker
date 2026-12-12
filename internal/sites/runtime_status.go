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

const observedRuntimeFailure = "Some site containers are unavailable or unhealthy. Inspect the site before continuing."

// observeRuntimeLocked reconciles settled lifecycle records without clearing
// failed operations or interpreting a snapshot taken during a worker mutation.
func (m *Manager) observeRuntimeLocked(rec record) (Site, error) {
	return m.inspectRuntimeLocked(rec, true)
}

func (m *Manager) inspectRuntimeLocked(rec record, persist bool) (Site, error) {
	observedFailure := rec.Status == "failed" && rec.Error == observedRuntimeFailure &&
		rec.Operation == "" && rec.RuntimeUpgradeID == ""
	if rec.Status != "ready" && rec.Status != "stopped" && rec.Status != "removed" && !observedFailure {
		return rec.Site, nil
	}
	if !ownedProjectName(rec.Project, rec.Slug) {
		return Site{}, errors.New("invalid site runtime ownership")
	}
	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
	defer cancel()
	args := []string{"compose", "-p", rec.Project, "-f", filepath.Join(m.runtimeTemplates(rec), "compose.yaml"), "-f", filepath.Join(m.runtimeTemplates(rec), "compose.dev.yaml")}
	if rec.SyncNetwork != "" {
		args = append(args, "-f", filepath.Join(m.runtimeTemplates(rec), "compose.sync.yaml"))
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
		if persist {
			runErr = errors.Join(runErr, m.clearStopConfirmationLocked(rec))
		}
		return Site{}, fmt.Errorf("inspect site %s runtime: %w", rec.Slug, runErr)
	}
	containers, err := decodeRuntimeContainers(output.Bytes())
	if err != nil {
		if persist {
			err = errors.Join(err, m.clearStopConfirmationLocked(rec))
		}
		return Site{}, fmt.Errorf("decode site %s runtime: %w", rec.Slug, err)
	}
	required := map[string]bool{"wordpress": false, "mariadb": false, "dev-tools": false}
	if rec.Environment != "" && rec.Environment != "development" {
		delete(required, "dev-tools")
	}
	if rec.DNSProxyEnabled {
		required["dns-proxy"] = false
	}
	active, found, unhealthy, anyActive := false, false, false, false
	for _, container := range containers {
		state := strings.ToLower(container.State)
		if state != "exited" && state != "stopped" && state != "created" && state != "dead" && state != "removed" {
			anyActive = true
		}
		if _, ok := required[container.Service]; !ok {
			continue
		}
		found = true
		if state != "exited" && state != "stopped" && state != "created" && state != "dead" && state != "removed" {
			active = true
		}
		healthy := state == "running" && (container.Health == "" || container.Health == "healthy")
		if container.Service == "dns-proxy" {
			healthy = state == "running" && container.Health == "healthy"
		}
		required[container.Service] = healthy
		if !healthy {
			unhealthy = true
		}
	}
	allRequired := true
	for _, healthy := range required {
		allRequired = allRequired && healthy
	}
	site := rec.Site
	switch {
	case !anyActive && !found:
		site.Status = "removed"
	case !anyActive && !active:
		site.Status = "stopped"
	case !unhealthy && allRequired:
		site.Status = "ready"
	default:
		site.Status = "failed"
		site.Error = observedRuntimeFailure
	}
	if site.Status != "failed" {
		site.Error = ""
	}
	confirmed := !anyActive && (site.Status == "stopped" || site.Status == "removed")
	// Keep lifecycle recovery available when the DNS sidecar is unavailable.
	dnsUnavailable := rec.DNSProxyEnabled && !required["dns-proxy"] && site.Status == "failed"
	for service, healthy := range required {
		if service != "dns-proxy" && !healthy {
			dnsUnavailable = false
		}
	}
	if persist && !dnsUnavailable && (site.Status != rec.Status || rec.Error != site.Error || rec.ConfirmedStopped != confirmed) {
		rec.Site = site
		rec.ConfirmedStopped = confirmed
		if err := m.writeRecord(rec); err != nil {
			return Site{}, err
		}
	}
	return site, nil
}

func (m *Manager) clearStopConfirmationLocked(rec record) error {
	if !rec.ConfirmedStopped {
		return nil
	}
	rec.ConfirmedStopped = false
	return m.writeRecord(rec)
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
