package sites

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type EmergencyProof struct {
	Generation string `json:"generation"`
	Metadata   string `json:"metadata"`
	Present    bool   `json:"present"`
	Status     string `json:"status"`
}

// InspectEmergency returns a short-lived observation, not permission to
// release: release repeats every check under the same registry and site locks.
func (m *Manager) InspectEmergency(slug string) (EmergencyProof, error) {
	var proof EmergencyProof
	err := m.withEmergencyProof(slug, func(intent *emergencyIntent, rec *record, metadata string) error {
		if intent.State != "active" && intent.State != "released" {
			return errors.New("no active emergency inspection fence")
		}
		if intent.State == "released" {
			metadata = intent.Proof
		}
		proof = EmergencyProof{Generation: intent.Generation, Metadata: metadata, Present: rec != nil, Status: "missing"}
		if rec != nil {
			proof.Status = rec.Status
		}
		return nil
	})
	return proof, err
}

func (m *Manager) ReleaseEmergency(slug string, proof EmergencyProof) error {
	return m.releaseEmergency(slug, proof, false)
}

// ReleaseEmergencyWithRuntimeCancellations fences unaccepted runtime UUIDs before
// releasing inspection, so delayed original requests cannot start afterwards.
func (m *Manager) ReleaseEmergencyWithRuntimeCancellations(slug string, proof EmergencyProof, ids []string) error {
	return m.releaseEmergencyWithRuntimeCancellations(slug, proof, false, ids)
}

func (m *Manager) releaseEmergency(slug string, proof EmergencyProof, expiry bool) error {
	return m.releaseEmergencyWithRuntimeCancellations(slug, proof, expiry, nil)
}

func (m *Manager) releaseEmergencyWithRuntimeCancellations(slug string, proof EmergencyProof, expiry bool, ids []string) error {
	if len(ids) > 16 {
		return ErrInvalid
	}
	return m.withEmergencyProof(slug, func(intent *emergencyIntent, rec *record, metadata string) error {
		if expiry && (intent.Purpose != "demo-expiry" || rec == nil || !rec.demoExpired(time.Now())) {
			return errors.New("demo expiry fence changed; inspection is required")
		}
		if intent.Generation != proof.Generation || proof.Generation == "" {
			return errors.New("emergency generation changed; inspect again")
		}
		if intent.State == "released" {
			if intent.Proof == proof.Metadata {
				for _, id := range ids {
					if !operationIDPattern.MatchString(id) || id != strings.ToLower(id) {
						return ErrInvalid
					}
					if !errors.Is(m.assertRuntimeUpgradeNotCancelled(slug, id), ErrConflict) {
						return errors.New("runtime cancellation was not confirmed before emergency release")
					}
				}
				return nil
			}
			return errors.New("emergency proof changed; inspect again")
		}
		if intent.State != "active" || metadata != proof.Metadata || proof.Present != (rec != nil) {
			return errors.New("site metadata changed; inspect again")
		}
		for _, id := range ids {
			if err := m.cancelUnacceptedRuntimeUpgrade(slug, id, rec); err != nil {
				return err
			}
		}
		if rec != nil {
			if rec.RuntimeUpgradeID != "" {
				rec.Status = "failed"
			} else if rec.Status != "removed" && !(rec.Status == "purge_failed" && rec.demoExpired(time.Now())) {
				rec.Status = "stopped"
			}
			rec.ConfirmedStopped = true
			if rec.RuntimeUpgradeID == "" {
				rec.Error = ""
			}
			if err := m.writeRecord(*rec); err != nil {
				return fmt.Errorf("persist inspected stopped state: %w", err)
			}
		}
		return m.emergency.writeIntent(slug, emergencyIntent{Generation: intent.Generation, State: "released", Proof: proof.Metadata, Purpose: intent.Purpose})
	})
}

func (m *Manager) withEmergencyProof(slug string, fn func(*emergencyIntent, *record, string) error) error {
	if !slugPattern.MatchString(slug) {
		return ErrInvalid
	}
	if !m.emergency.stopMu.TryLock() {
		return errors.New("another emergency request is active; inspect again")
	}
	defer m.emergency.stopMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for !m.mu.TryLock() {
		select {
		case <-ctx.Done():
			return errors.New("worker activity is still active; inspection is unconfirmed")
		case <-time.After(20 * time.Millisecond):
		}
	}
	defer m.mu.Unlock()
	m.emergency.mu.Lock()
	defer m.emergency.mu.Unlock()
	if m.emergency.orphaned[slug] {
		return errors.New("a previous worker operation cannot be confirmed stopped")
	}
	intent, err := m.emergency.readIntent(slug)
	if err != nil || intent == nil || intent.State == "legacy" {
		return errors.Join(errors.New("emergency generation unavailable; retry the stop before inspection"), err)
	}
	for op := range m.emergency.active {
		if _, ok := op.slugs[slug]; ok {
			return errors.New("site operations are still active; inspection is unconfirmed")
		}
	}
	rec, err := m.emergencyRecord(slug)
	var current *record
	if errors.Is(err, ErrNotFound) {
		if _, statErr := os.Lstat(filepath.Join(m.root, slug)); !errors.Is(statErr, os.ErrNotExist) {
			return errors.New("missing site ownership could not be verified")
		}
		if err := m.assertNoMissingProjectContainers(ctx, slug); err != nil {
			return err
		}
	} else if err != nil {
		return fmt.Errorf("site metadata is unconfirmed: %w", err)
	} else {
		if rec.Status != "failed" && rec.Status != "stopped" && rec.Status != "removed" &&
			!(rec.Status == "purge_failed" && rec.demoExpired(time.Now())) {
			return errors.New("site operation state has not settled")
		}
		ids, err := m.runningProjectContainers(ctx, rec.Project)
		if err != nil || len(ids) != 0 {
			return errors.Join(errors.New("owned containers are still running or unconfirmed"), err)
		}
		current = &rec
	}
	data, err := json.Marshal(current)
	if err != nil {
		return err
	}
	hash := sha256.Sum256(append([]byte(slug+":"), data...))
	return fn(intent, current, hex.EncodeToString(hash[:]))
}

var safeProjectLabel = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

func (m *Manager) assertNoMissingProjectContainers(ctx context.Context, slug string) error {
	output := &boundedOutput{limit: 1 << 20}
	if err := m.runner.Run(ctx, m.engine, []string{"ps", "--filter", "label=com.docker.compose.project", "--format", `{{.Label "com.docker.compose.project"}}`}, nil, output); err != nil {
		return fmt.Errorf("inspect missing site containers: %w", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(output.buffer.String()), "\n") {
		if line == "" {
			continue
		}
		if !safeProjectLabel.MatchString(line) {
			return errors.New("container project labels could not be verified")
		}
		if ownedProjectName(line, slug) {
			return errors.New("a missing site's owned containers are still running")
		}
	}
	return nil
}
