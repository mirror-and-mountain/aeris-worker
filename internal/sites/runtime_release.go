package sites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/mirror-and-mountain/aeris-worker/internal/runtimerelease"
	"github.com/mirror-and-mountain/aeris-worker/internal/stack"
)

type runtimeBinding struct {
	Release runtimerelease.Snapshot `json:"release"`
	SiteUID string                  `json:"site_uid"`
	SiteGID string                  `json:"site_gid"`
}

// RuntimeReleaseCandidate is a validated immutable release selected by version.
type RuntimeReleaseCandidate struct {
	Reference string                  `json:"reference"`
	Manifest  runtimerelease.Manifest `json:"manifest"`
}

const runtimeDefaultFile = ".runtime-default.json"

func validRuntimeDatabaseDirectory(name string) bool {
	suffix := strings.TrimPrefix(name, "database-runtime-")
	return name == "database-runtime-"+suffix && len(suffix) == 32 &&
		strings.Trim(suffix, "0123456789abcdef") == ""
}

func (m *Manager) validateDatabaseDirectories(rec record) error {
	if len(rec.RetainedDatabases) > 128 {
		return errors.New("too many retained runtime databases")
	}
	seen := make(map[string]bool, len(rec.RetainedDatabases))
	for _, name := range rec.RetainedDatabases {
		if !validRuntimeDatabaseDirectory(name) || seen[name] {
			return errors.New("invalid retained runtime database")
		}
		info, err := os.Lstat(filepath.Join(m.root, rec.Slug, name))
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("retained runtime database directory is missing or unsafe")
		}
		seen[name] = true
	}
	if rec.DatabaseDirectory != "" && !seen[rec.DatabaseDirectory] {
		return errors.New("active runtime database is not retained")
	}
	return nil
}

func (m *Manager) loadRuntimeDefault() error {
	filename := filepath.Join(m.root, runtimeDefaultFile)
	info, err := os.Lstat(filename)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 ||
		info.Mode().Perm()&0077 != 0 || info.Size() > 16384 {
		return errors.New("default runtime configuration is missing or unsafe")
	}
	data, err := os.ReadFile(filename)
	if err != nil {
		return fmt.Errorf("read default runtime: %w", err)
	}
	var snapshot runtimerelease.Snapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return fmt.Errorf("decode default runtime: %w", err)
	}
	if _, err := runtimerelease.VerifyForUse(m.root, snapshot); err != nil {
		return fmt.Errorf("verify default runtime: %w", err)
	}
	m.runtimeDefault = &snapshot
	return nil
}

func (m *Manager) applyRuntimeDefault(rec *record) error {
	if m.runtimeDefaultErr != nil {
		return fmt.Errorf("default runtime configuration is unavailable: %w", m.runtimeDefaultErr)
	}
	if m.runtimeDefault == nil {
		return nil
	}
	if _, err := runtimerelease.VerifyForUse(m.root, *m.runtimeDefault); err != nil {
		return fmt.Errorf("verify default runtime: %w", err)
	}
	uid, gid := m.runtimeIDs(*rec)
	rec.Runtime = &runtimeBinding{Release: *m.runtimeDefault, SiteUID: uid, SiteGID: gid}
	rec.RuntimeVersion = m.runtimeDefault.Manifest.Version
	rec.RuntimeReference = m.runtimeDefault.Reference
	rec.MariaDBSeries = m.runtimeDefault.Manifest.MariaDBSeries
	return nil
}

// DefaultRuntimeRelease returns the verified default used only for new environments.
func (m *Manager) DefaultRuntimeRelease() (*runtimerelease.Snapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.runtimeDefaultErr != nil {
		return nil, fmt.Errorf("default runtime configuration is unavailable: %w", m.runtimeDefaultErr)
	}
	if m.runtimeDefault == nil {
		return nil, nil
	}
	if _, err := runtimerelease.VerifyForUse(m.root, *m.runtimeDefault); err != nil {
		return nil, fmt.Errorf("verify default runtime: %w", err)
	}
	snapshot := *m.runtimeDefault
	return &snapshot, nil
}

// SetDefaultRuntimeRelease explicitly selects an immutable release for future environments.
func (m *Manager) SetDefaultRuntimeRelease(ctx context.Context, reference, version string) (*runtimerelease.Snapshot, error) {
	runner, ok := m.runner.(splitRunner)
	if !ok {
		return nil, errors.New("container engine cannot separate release output from diagnostics")
	}
	bundle, err := runtimerelease.Fetch(ctx, runner, m.engine, reference, version, m.environment(record{}, Request{}))
	if errors.Is(err, runtimerelease.ErrInvalidRelease) {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	snapshot, err := runtimerelease.Retain(m.root, reference, bundle)
	if err != nil {
		return nil, fmt.Errorf("retain default runtime: %w", err)
	}
	if _, err := runtimerelease.VerifyForUse(m.root, snapshot); err != nil {
		return nil, fmt.Errorf("validate default runtime: %w", err)
	}
	if err := writePrivateJSON(m.root, runtimeDefaultFile, snapshot); err != nil {
		return nil, fmt.Errorf("save default runtime: %w", err)
	}
	m.runtimeDefault = &snapshot
	m.runtimeDefaultErr = nil
	return &snapshot, nil
}

func validRuntimeID(id string) bool {
	value, err := strconv.ParseUint(id, 10, 31)
	return err == nil && value != 0 && strconv.FormatUint(value, 10) == id
}

func (m *Manager) runtimeIDs(rec record) (string, string) {
	if rec.Identity != nil {
		id := strconv.FormatUint(uint64(rec.Identity.ID), 10)
		return id, id
	}
	if rec.Runtime != nil {
		return rec.Runtime.SiteUID, rec.Runtime.SiteGID
	}
	return m.siteUID, m.siteGID
}

func (m *Manager) runtimeTemplates(rec record) string {
	if rec.Runtime == nil {
		return stack.Dir(m.root, rec.Application)
	}
	return runtimerelease.TemplatesPath(m.root, rec.Runtime.Release, rec.Application)
}

// composeArgs starts a Compose command for a site with the given template
// layers, each followed by the site application's overlay when it has one.
func (m *Manager) composeArgs(rec record, layers ...string) []string {
	return append([]string{"compose", "-p", rec.Project}, stack.ComposeFiles(m.runtimeTemplates(rec), rec.Application, layers...)...)
}

// siteLayers returns the Compose layers that define a site's running services.
func siteLayers(rec record) []string {
	if rec.SyncNetwork != "" {
		return []string{"compose.yaml", "compose.dev.yaml", "compose.sync.yaml"}
	}
	return []string{"compose.yaml", "compose.dev.yaml"}
}

// localImage returns the local tag of a site image role. Tags mirror the
// published names: aeris-worker-<role> for shared roles and
// aeris-worker-<app>-<role> for app-specific ones. Release-pinned sites add the
// release digest so each release builds its own images.
func (m *Manager) localImage(rec record, role string) string {
	app := ""
	if slices.Contains(runtimerelease.ApplicationImageRoles, role) {
		app = rec.Application
	}
	name := strings.TrimPrefix(runtimerelease.ImageName(app, role), "ghcr.io/mirror-and-mountain/")
	uid, gid := m.runtimeIDs(rec)
	tag := uid + "-" + gid
	if rec.Runtime != nil {
		name += "-" + strings.TrimPrefix(rec.Runtime.Release.Reference, "ghcr.io/mirror-and-mountain/aeris-worker-release@sha256:")
	} else if role == "editor" {
		tag = editorVersion + "-" + tag
	}
	return name + ":" + tag
}

// runtimeImage returns the local tag of a site's application runtime image.
func (m *Manager) runtimeImage(rec record) string {
	return m.localImage(rec, "runtime")
}

// InspectRuntimeRelease validates the manifest and templates of an immutable release.
func (m *Manager) InspectRuntimeRelease(ctx context.Context, reference, version string) (runtimerelease.Manifest, error) {
	runner, ok := m.runner.(splitRunner)
	if !ok {
		return runtimerelease.Manifest{}, errors.New("container engine cannot separate release output from diagnostics")
	}
	bundle, err := runtimerelease.Fetch(ctx, runner, m.engine, reference, version, m.environment(record{}, Request{}))
	if errors.Is(err, runtimerelease.ErrInvalidRelease) {
		return runtimerelease.Manifest{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if err != nil {
		return runtimerelease.Manifest{}, err
	}
	if err := m.retainRuntimeRelease(ctx, reference, bundle); err != nil {
		return runtimerelease.Manifest{}, err
	}
	return bundle.Manifest, nil
}

// ResolveRuntimeRelease resolves a published version and retains its exact digest.
func (m *Manager) ResolveRuntimeRelease(ctx context.Context, version string) (RuntimeReleaseCandidate, error) {
	runner, ok := m.runner.(splitRunner)
	if !ok {
		return RuntimeReleaseCandidate{}, errors.New("container engine cannot separate release output from diagnostics")
	}
	reference, bundle, err := runtimerelease.Resolve(ctx, runner, m.engine, version, m.environment(record{}, Request{}))
	if errors.Is(err, runtimerelease.ErrInvalidRelease) {
		return RuntimeReleaseCandidate{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if err != nil {
		return RuntimeReleaseCandidate{}, err
	}
	if err := m.retainRuntimeRelease(ctx, reference, bundle); err != nil {
		return RuntimeReleaseCandidate{}, err
	}
	return RuntimeReleaseCandidate{Reference: reference, Manifest: bundle.Manifest}, nil
}

func (m *Manager) retainRuntimeRelease(ctx context.Context, reference string, bundle runtimerelease.Bundle) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	snapshot, err := runtimerelease.Retain(m.root, reference, bundle)
	if err != nil {
		return fmt.Errorf("retain runtime release: %w", err)
	}
	if _, err := runtimerelease.VerifyForUse(m.root, snapshot); err != nil {
		return fmt.Errorf("verify retained runtime release: %w", err)
	}
	return nil
}
