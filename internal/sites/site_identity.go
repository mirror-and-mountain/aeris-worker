package sites

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	siteIdentityFile          = ".site-identities.json"
	siteIdentityMarker        = ".site-identities-initialized"
	siteIdentityJournal       = ".site-identities-journal"
	siteIdentityJournalHeader = `"identity-journal-v1"`
)

type siteIdentity struct {
	ID uint32 `json:"id"`
}

type siteIdentityRegistry struct {
	Start        uint32            `json:"start"`
	End          uint32            `json:"end"`
	Next         uint32            `json:"next"`
	Reservations map[string]string `json:"reservations"`
}

func privateRegularFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 || info.Size() > limit {
		return nil, fmt.Errorf("unsafe private file %s", path)
	}
	return os.ReadFile(path)
}

func (m *Manager) configureSiteIdentities() error {
	startValue, endValue := os.Getenv("AERIS_SITE_ID_START"), os.Getenv("AERIS_SITE_ID_END")
	var start, end uint64
	if startValue != "" || endValue != "" {
		var e1, e2 error
		start, e1 = strconv.ParseUint(startValue, 10, 31)
		end, e2 = strconv.ParseUint(endValue, 10, 31)
		if e1 != nil || e2 != nil || start < 100000 || end < start || end-start > 65535 {
			return errors.New("set an exclusive site ID range of at most 65536 IDs starting at 100000 or higher")
		}
	}
	registry, uninitialized, err := readSiteIdentities(m.root, uint32(start), uint32(end))
	if err != nil {
		return err
	}
	if startValue == "" && endValue == "" {
		return nil
	}
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		return errors.New("per-environment identities require a privileged Linux worker")
	}
	if err := m.verifyIdentityEngine(); err != nil {
		return err
	}
	if uninitialized {
		if err := writePrivateJSON(m.root, siteIdentityMarker, true); err != nil {
			return fmt.Errorf("initialize site identity marker: %w", err)
		}
		if err := writePrivateJSON(m.root, siteIdentityJournal, "identity-journal-v1"); err != nil {
			return fmt.Errorf("initialize site identity journal: %w", err)
		}
		registry = &siteIdentityRegistry{Start: uint32(start), End: uint32(end), Next: uint32(start), Reservations: map[string]string{}}
		if err := writePrivateJSON(m.root, siteIdentityFile, registry); err != nil {
			return fmt.Errorf("initialize site identities: %w", err)
		}
	}
	m.identities = registry
	return nil
}

// readSiteIdentities verifies existing identity state without initializing it.
func readSiteIdentities(root string, start, end uint32) (*siteIdentityRegistry, bool, error) {
	markerData, markerErr := privateRegularFile(filepath.Join(root, siteIdentityMarker), 1024)
	if markerErr != nil && !errors.Is(markerErr, os.ErrNotExist) {
		return nil, false, markerErr
	}
	if markerErr == nil && string(markerData) != "true" {
		return nil, false, errors.New("invalid site identity initialization marker")
	}
	data, err := privateRegularFile(filepath.Join(root, siteIdentityFile), 4<<20)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	journal, journalErr := privateRegularFile(filepath.Join(root, siteIdentityJournal), 4<<20)
	if journalErr != nil && !errors.Is(journalErr, os.ErrNotExist) {
		return nil, false, journalErr
	}
	if start == 0 && end == 0 {
		if markerErr == nil || err == nil || journalErr == nil {
			return nil, false, errors.New("site identity range is required for this worker")
		}
		return nil, false, nil
	}
	if start < 100000 || end < start || end > 1<<31-1 || end-start > 65535 {
		return nil, false, errors.New("set an exclusive site ID range of at most 65536 IDs starting at 100000 or higher")
	}
	if errors.Is(err, os.ErrNotExist) && errors.Is(markerErr, os.ErrNotExist) && errors.Is(journalErr, os.ErrNotExist) {
		entries, err := os.ReadDir(root)
		if err != nil {
			return nil, false, err
		}
		for _, entry := range entries {
			if slugPattern.MatchString(entry.Name()) {
				return nil, false, errors.New("per-environment identities require an empty worker; remove existing environments first")
			}
		}
		return nil, true, nil
	}
	if err != nil || markerErr != nil || journalErr != nil {
		return nil, false, errors.New("site identity registry, journal or initialization marker is missing or unsafe")
	}
	var registry siteIdentityRegistry
	if err := json.Unmarshal(data, &registry); err != nil {
		return nil, false, fmt.Errorf("decode site identities: %w", err)
	}
	if registry.Start != start || registry.End != end || registry.Next < registry.Start ||
		uint64(registry.Next) > uint64(registry.End)+1 || len(registry.Reservations) != int(registry.Next-registry.Start) {
		return nil, false, errors.New("site identity registry does not match its reserved range")
	}
	for id := registry.Start; id < registry.Next; id++ {
		if !slugPattern.MatchString(registry.Reservations[strconv.FormatUint(uint64(id), 10)]) {
			return nil, false, errors.New("invalid site identity reservation")
		}
	}
	if err := verifySiteIdentityJournal(journal, &registry); err != nil {
		return nil, false, err
	}
	return &registry, false, nil
}

func verifySiteIdentityJournal(journal []byte, registry *siteIdentityRegistry) error {
	var expected strings.Builder
	expected.WriteString(siteIdentityJournalHeader)
	for id := registry.Start; id < registry.Next; id++ {
		value := strconv.FormatUint(uint64(id), 10)
		expected.WriteByte('\n')
		expected.WriteString(value)
		expected.WriteByte(' ')
		expected.WriteString(registry.Reservations[value])
	}
	if string(journal) != expected.String() {
		return errors.New("site identity journal does not match the registry")
	}
	return nil
}

func (m *Manager) appendSiteIdentityJournal(id uint32, slug string) error {
	file, err := os.OpenFile(filepath.Join(m.root, siteIdentityJournal), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return fmt.Errorf("open site identity journal: %w", err)
	}
	_, writeErr := io.WriteString(file, "\n"+strconv.FormatUint(uint64(id), 10)+" "+slug)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return fmt.Errorf("persist site identity journal: %w", err)
	}
	return nil
}

func (m *Manager) verifyIdentityEngine() error {
	if m.engine != "docker" {
		return errors.New("per-environment identities require a local rootful Docker engine")
	}
	if host := os.Getenv("DOCKER_HOST"); host != "" && host != "unix:///var/run/docker.sock" {
		return errors.New("per-environment identities require the local Docker socket")
	}
	for _, name := range []string{"uid_map", "gid_map"} {
		data, err := os.ReadFile(filepath.Join("/proc/self", name))
		if err != nil {
			return fmt.Errorf("inspect worker %s: %w", name, err)
		}
		if strings.Join(strings.Fields(string(data)), " ") != "0 0 4294967295" {
			return errors.New("per-environment identities do not support user namespace remapping")
		}
	}
	ctx, cancel := context.WithTimeout(m.ctx, 15*time.Second)
	defer cancel()
	var output bytes.Buffer
	if err := m.runner.Run(ctx, "docker", []string{"context", "inspect", "--format", "{{.Endpoints.docker.Host}}"}, os.Environ(), &output); err != nil {
		return fmt.Errorf("inspect Docker context: %w", err)
	}
	if strings.TrimSpace(output.String()) != "unix:///var/run/docker.sock" {
		return errors.New("per-environment identities require the local Docker socket")
	}
	output.Reset()
	if err := m.runner.Run(ctx, "docker", []string{"info", "--format", "{{json .SecurityOptions}}"}, os.Environ(), &output); err != nil {
		return fmt.Errorf("inspect Docker security options: %w", err)
	}
	var options []string
	if err := json.Unmarshal(bytes.TrimSpace(output.Bytes()), &options); err != nil || options == nil {
		return errors.New("invalid Docker security options")
	}
	for _, option := range options {
		if option == "name=rootless" || strings.HasPrefix(option, "name=rootless,") ||
			option == "name=userns" || strings.HasPrefix(option, "name=userns,") {
			return errors.New("per-environment identities do not support rootless or remapped Docker")
		}
	}
	return nil
}

func hostIdentityAvailable(id uint32) error {
	value := strconv.FormatUint(uint64(id), 10)
	for _, database := range []string{"passwd", "group"} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		cmd := exec.CommandContext(ctx, "getent", database, value)
		err := cmd.Run()
		contextErr := ctx.Err()
		cancel()
		if contextErr != nil {
			return fmt.Errorf("check host %s ID %s: %w", database, value, contextErr)
		}
		if err == nil {
			return fmt.Errorf("site ID %s is already assigned in the host %s database", value, database)
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 2 {
			return fmt.Errorf("check host %s ID %s: %w", database, value, err)
		}
	}
	return nil
}

func (m *Manager) verifySiteIdentityState() error {
	if m.identityErr != nil {
		return fmt.Errorf("site identity state requires worker restart: %w", m.identityErr)
	}
	marker, err := privateRegularFile(filepath.Join(m.root, siteIdentityMarker), 1024)
	if err != nil {
		return fmt.Errorf("read site identity marker: %w", err)
	}
	if string(marker) != "true" {
		return errors.New("invalid site identity initialization marker")
	}
	data, err := privateRegularFile(filepath.Join(m.root, siteIdentityFile), 4<<20)
	if err != nil {
		return fmt.Errorf("read site identity registry: %w", err)
	}
	var persisted siteIdentityRegistry
	if err := json.Unmarshal(data, &persisted); err != nil {
		return fmt.Errorf("decode site identity registry: %w", err)
	}
	if !reflect.DeepEqual(&persisted, m.identities) {
		return errors.New("site identity registry changed unexpectedly")
	}
	journal, err := privateRegularFile(filepath.Join(m.root, siteIdentityJournal), 4<<20)
	if err != nil {
		return fmt.Errorf("read site identity journal: %w", err)
	}
	if err := verifySiteIdentityJournal(journal, m.identities); err != nil {
		return err
	}
	return nil
}

func (m *Manager) reserveSiteIdentity(slug string) (*siteIdentity, error) {
	m.identityMu.Lock()
	defer m.identityMu.Unlock()
	if !slugPattern.MatchString(slug) {
		return nil, fmt.Errorf("%w: invalid site identity owner", ErrInvalid)
	}
	if m.identities == nil {
		return nil, nil
	}
	if err := m.verifySiteIdentityState(); err != nil {
		return nil, err
	}
	registry := m.identities
	if registry.Next > registry.End {
		return nil, errors.New("site identity range is exhausted")
	}
	id := registry.Next
	if err := hostIdentityAvailable(id); err != nil {
		return nil, err
	}
	next := siteIdentityRegistry{Start: registry.Start, End: registry.End, Next: id + 1, Reservations: make(map[string]string, len(registry.Reservations)+1)}
	for key, value := range registry.Reservations {
		next.Reservations[key] = value
	}
	next.Reservations[strconv.FormatUint(uint64(id), 10)] = slug
	if err := m.appendSiteIdentityJournal(id, slug); err != nil {
		m.identityErr = err
		return nil, err
	}
	if err := writePrivateJSON(m.root, siteIdentityFile, next); err != nil {
		m.identityErr = err
		return nil, fmt.Errorf("reserve site identity: %w", err)
	}
	m.identities = &next
	return &siteIdentity{ID: id}, nil
}

func (m *Manager) validateSiteIdentity(rec record) error {
	m.identityMu.RLock()
	defer m.identityMu.RUnlock()
	if m.identities == nil {
		if rec.Identity != nil {
			return errors.New("site identity registry is unavailable")
		}
		return nil
	}
	if err := m.verifySiteIdentityState(); err != nil {
		return err
	}
	if rec.Identity == nil || m.identities.Reservations[strconv.FormatUint(uint64(rec.Identity.ID), 10)] != rec.Slug {
		return errors.New("site identity reservation is missing or invalid")
	}
	if err := hostIdentityAvailable(rec.Identity.ID); err != nil {
		return err
	}
	if rec.Runtime != nil {
		id := strconv.FormatUint(uint64(rec.Identity.ID), 10)
		if rec.Runtime.SiteUID != id || rec.Runtime.SiteGID != id {
			return errors.New("site runtime ownership does not match its identity")
		}
	}
	return nil
}
