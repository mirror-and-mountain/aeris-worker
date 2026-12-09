package sites

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

func (m *Manager) recoverRuntimeUpgrades() error {
	entries, err := os.ReadDir(m.root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !slugPattern.MatchString(entry.Name()) {
			continue
		}
		rec, err := m.emergencyRecord(entry.Name())
		if err != nil {
			return err
		}
		if rec.RuntimeUpgradeID != "" {
			if !operationIDPattern.MatchString(rec.RuntimeUpgradeID) || rec.RuntimeUpgradeID != strings.ToLower(rec.RuntimeUpgradeID) {
				return errors.New("invalid interrupted runtime upgrade identity")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			stopErr := m.stopProjectContainers(ctx, rec.Project)
			cancel()
			message := "Worker restarted during runtime upgrade; inspect its safety backup and recover the fenced environment."
			rec.Status, rec.Operation, rec.Error, rec.ConfirmedStopped = "failed", "runtime-upgrade", message, false
			if err := errors.Join(stopErr, m.writeRecord(rec)); err != nil {
				return fmt.Errorf("fence interrupted runtime upgrade %s: %w", rec.Slug, err)
			}
		}
		dir := m.runtimeUpgradeDir(rec.Slug)
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) && rec.RuntimeUpgradeID == "" {
			continue
		}
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
			return fmt.Errorf("runtime upgrade journal directory for %s is missing or unsafe", rec.Slug)
		}
		journals, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		found := rec.RuntimeUpgradeID == ""
		for _, journal := range journals {
			id := strings.TrimSuffix(journal.Name(), ".json")
			if id == journal.Name() || !operationIDPattern.MatchString(id) || id != strings.ToLower(id) {
				continue
			}
			j, err := m.readRuntimeUpgrade(rec.Slug, id)
			if err != nil {
				return err
			}
			if id == rec.RuntimeUpgradeID {
				found = true
			}
			if j.State == "queued" || j.State == "running" || (id == rec.RuntimeUpgradeID && j.State == "succeeded") {
				message := "Worker restarted before runtime upgrade completion was confirmed; inspect the environment and safety backup."
				j.State, j.Phase, j.Error = "failed", "failed", &message
				if err := m.writeRuntimeUpgrade(j); err != nil {
					return err
				}
			}
		}
		if !found {
			return fmt.Errorf("runtime upgrade journal for %s is missing", rec.Slug)
		}
	}
	return nil
}
