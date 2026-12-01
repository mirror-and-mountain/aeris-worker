package sites

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Operate starts, stops or removes a site's containers without deleting its data.
func (m *Manager) Operate(slug, action string) (Site, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return Site{}, err
	}
	if err := m.syncConflictLocked(rec); err != nil {
		return Site{}, err
	}
	if rec.Status == "provisioning" || rec.Status == "operating" || rec.Status == "purging" || rec.Status == "purge_failed" {
		return Site{}, fmt.Errorf("%w: %s", ErrConflict, rec.Status)
	}
	if rec.Status != "ready" && rec.Status != "stopped" && rec.Status != "removed" && rec.Status != "failed" {
		return Site{}, fmt.Errorf("%w: unknown site state", ErrConflict)
	}

	var args []string
	switch action {
	case "start":
		if rec.Status != "stopped" && rec.Status != "removed" {
			return Site{}, fmt.Errorf("%w: only stopped or removed sites can be started", ErrConflict)
		}
		args = []string{"up", "-d", "--build"}
	case "stop":
		if rec.Status == "stopped" || rec.Status == "removed" {
			return rec.Site, nil
		}
		args = []string{"stop"}
	case "remove":
		if rec.Status == "removed" {
			return rec.Site, nil
		}
		args = []string{"down", "--remove-orphans"}
	default:
		return Site{}, fmt.Errorf("%w: unknown lifecycle action", ErrInvalid)
	}

	previousStatus, previousError := rec.Status, rec.Error
	rec.Status = "operating"
	rec.Error = ""
	if err := m.writeRecord(rec); err != nil {
		return Site{}, err
	}
	if action != "start" && rec.SSH.State != "" && rec.SSH.State != "disabled" {
		if err := m.runSSH(rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard); err != nil {
			rec.Status = "failed"
			rec.Error = "Failed to stop SSH; inspect the site before recovery."
			return Site{}, errors.Join(fmt.Errorf("stop SSH sidecar: %w", err), m.writeRecord(rec))
		}
	}
	if err := m.runLifecycle(rec, args); err != nil {
		rec.Status = "failed"
		rec.Error = "Lifecycle operation failed; inspect the site and lifecycle log."
		if saveErr := m.writeRecord(rec); saveErr != nil {
			return Site{}, errors.Join(err, saveErr)
		}
		return Site{}, err
	}
	if action == "start" {
		if err := m.checkReady(m.ctx, rec); err != nil {
			rec.Status = "failed"
			rec.Error = "Site did not become ready after starting; inspect the site and lifecycle log."
			if saveErr := m.writeRecord(rec); saveErr != nil {
				return Site{}, errors.Join(fmt.Errorf("site readiness check failed: %w", err), saveErr)
			}
			return Site{}, fmt.Errorf("site readiness check failed: %w", err)
		}
		if rec.SSH.State == "enabled" {
			if err := m.startSSH(rec); err != nil {
				rec.Status = "failed"
				rec.Error = "SSH did not start; inspect the site before recovery."
				cleanup := m.runSSH(rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard)
				return Site{}, errors.Join(fmt.Errorf("start SSH sidecar: %w", err), cleanup, m.writeRecord(rec))
			}
		}
		rec.Status = "ready"
		rec.Error = ""
	} else if previousStatus != "failed" {
		rec.Status = map[string]string{"stop": "stopped", "remove": "removed"}[action]
		rec.Error = ""
	} else {
		rec.Status, rec.Error = previousStatus, previousError
	}
	if err := m.writeRecord(rec); err != nil {
		return Site{}, err
	}
	return rec.Site, nil
}

// Purge permanently deletes site containers, volumes and the private site directory.
func (m *Manager) Purge(slug, confirmation string) error {
	if !slugPattern.MatchString(slug) || confirmation != slug {
		return fmt.Errorf("%w: confirmation must exactly match the site slug", ErrInvalid)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return err
	}
	if err := m.syncConflictLocked(rec); err != nil {
		return err
	}
	if rec.Status == "provisioning" || rec.Status == "operating" || rec.Status == "purging" {
		return fmt.Errorf("%w: %s", ErrConflict, rec.Status)
	}
	if rec.ManagedIngress {
		return fmt.Errorf("%w: remove and confirm managed ingress before deleting this site", ErrConflict)
	}
	if rec.SourceSiteSlug == "" {
		sites, err := m.listLocked()
		if err != nil {
			return err
		}
		for _, site := range sites {
			if site.SourceSiteSlug == slug {
				return fmt.Errorf("%w: remove child environments before deleting their root", ErrConflict)
			}
		}
	}
	rec.Status = "purging"
	rec.Error = ""
	if err := m.writeRecord(rec); err != nil {
		return err
	}
	if rec.SSH.State != "" && rec.SSH.State != "disabled" {
		if err := m.runSSH(rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard); err != nil {
			return m.purgeFailure(rec, fmt.Errorf("stop SSH sidecar: %w", err))
		}
	}
	if err := m.runLifecycle(rec, []string{"down", "--volumes", "--remove-orphans"}); err != nil {
		return m.purgeFailure(rec, err)
	}
	if rec.SourceSiteSlug == "" && rec.SyncNetwork != "" {
		if err := m.removeSyncNetwork(rec); err != nil {
			return m.purgeFailure(rec, fmt.Errorf("remove sync network: %w", err))
		}
	}

	dir := filepath.Join(m.root, slug)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return m.purgeFailure(rec, err)
	}
	for _, entry := range entries {
		if entry.Name() == "site.json" {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return m.purgeFailure(rec, err)
		}
	}
	if err := os.Remove(filepath.Join(dir, "site.json")); err != nil {
		return m.purgeFailure(rec, err)
	}
	if err := os.Remove(dir); err != nil {
		if saveErr := m.writeRecord(rec); saveErr != nil {
			return errors.Join(fmt.Errorf("remove site directory: %w", err), saveErr)
		}
		return m.purgeFailure(rec, err)
	}
	return nil
}

func (m *Manager) purgeFailure(rec record, err error) error {
	rec.Status = "purge_failed"
	rec.Error = "Deletion did not complete; inspect the site and lifecycle log before retrying."
	if saveErr := m.writeRecord(rec); saveErr != nil {
		return errors.Join(fmt.Errorf("delete site data: %w", err), saveErr)
	}
	return fmt.Errorf("delete site data: %w", err)
}

func (m *Manager) lifecycleRecord(slug string) (record, error) {
	if !slugPattern.MatchString(slug) {
		return record{}, ErrNotFound
	}
	info, err := os.Lstat(filepath.Join(m.root, slug))
	if errors.Is(err, os.ErrNotExist) {
		return record{}, ErrNotFound
	}
	if err != nil {
		return record{}, fmt.Errorf("inspect site directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return record{}, errors.New("site directory is not a real directory")
	}
	rec, err := m.readRecord(slug)
	if err != nil {
		return record{}, err
	}
	prefix := "aeris-" + slug + "-"
	suffix := strings.TrimPrefix(rec.Project, prefix)
	if !strings.HasPrefix(rec.Project, prefix) || len(suffix) != 12 || strings.Trim(suffix, "0123456789abcdef") != "" {
		return record{}, errors.New("invalid site project identifier")
	}
	if rec.SyncNetwork != "" {
		networkSuffix := strings.TrimPrefix(rec.SyncNetwork, "aeris-sync-")
		if rec.SyncNetwork != "aeris-sync-"+networkSuffix || len(networkSuffix) != 12 || strings.Trim(networkSuffix, "0123456789abcdef") != "" || rec.SyncAlias != "sync-"+suffix {
			return record{}, errors.New("invalid site sync network")
		}
	}
	return rec, nil
}

func (m *Manager) runLifecycle(rec record, operation []string) error {
	output, err := os.OpenFile(filepath.Join(m.root, rec.Slug, "lifecycle.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("open lifecycle log: %w", err)
	}
	args := []string{"compose", "-p", rec.Project, "-f", filepath.Join(m.templates, "compose.yaml"), "-f", filepath.Join(m.templates, "compose.dev.yaml")}
	if rec.SyncNetwork != "" {
		args = append(args, "-f", filepath.Join(m.templates, "compose.sync.yaml"))
	}
	args = append(args, operation...)
	runErr := m.runner.Run(m.ctx, m.engine, args, m.environment(rec, Request{}), output)
	closeErr := output.Close()
	if runErr != nil || closeErr != nil {
		return fmt.Errorf("site lifecycle operation failed; inspect lifecycle.log: %w", errors.Join(runErr, closeErr))
	}
	return nil
}
