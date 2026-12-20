package sites

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var resourceHoldIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
var hostingSizeIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// HeldEnvironment binds checkout capacity to one exact environment request.
type HeldEnvironment struct {
	Slug      string             `json:"slug"`
	SizeID    string             `json:"size_id,omitempty"`
	Resources ResourceAllocation `json:"resources"`
}

type ResourceHoldRequest struct {
	ID               string                     `json:"id"`
	RootSlug         string                     `json:"root_slug"`
	ExpiresInSeconds int                        `json:"expires_in_seconds"`
	Environments     map[string]HeldEnvironment `json:"environments"`
}

type ResourceHold struct {
	ID           string                     `json:"id"`
	RootSlug     string                     `json:"root_slug"`
	ExpiresAt    time.Time                  `json:"expires_at"`
	Environments map[string]HeldEnvironment `json:"environments"`
	ManagedDNS   bool                       `json:"managed_dns"`
}

// ResourceHoldRenewal identifies both the observed and requested expiry.
type ResourceHoldRenewal struct {
	ExpectedExpiresAt time.Time `json:"expected_expires_at"`
	ExpiresAt         time.Time `json:"expires_at"`
}

func validateResourceHold(hold ResourceHold) error {
	if !resourceHoldIDPattern.MatchString(hold.ID) || !slugPattern.MatchString(hold.RootSlug) ||
		hold.ExpiresAt.IsZero() || len(hold.Environments) == 0 || len(hold.Environments) > 3 {
		return fmt.Errorf("%w: invalid capacity hold", ErrInvalid)
	}
	seen := make(map[string]bool)
	root := false
	for name, environment := range hold.Environments {
		if !validEnvironment(name) || !slugPattern.MatchString(environment.Slug) || seen[environment.Slug] ||
			(environment.SizeID != "" && !hostingSizeIDPattern.MatchString(environment.SizeID)) {
			return fmt.Errorf("%w: invalid or duplicate held environment", ErrInvalid)
		}
		if _, err := environment.Resources.total(name); err != nil {
			return err
		}
		root = root || environment.Slug == hold.RootSlug
		seen[environment.Slug] = true
	}
	if !root {
		return fmt.Errorf("%w: hold root must be an included environment", ErrInvalid)
	}
	return nil
}

func heldCredit(name string, environment HeldEnvironment, dns bool) (ReservationCredit, error) {
	total, err := environment.Resources.total(name)
	if err != nil {
		return ReservationCredit{}, err
	}
	if dns {
		total.CPUMillis += dnsProxyResourceLimit.CPUMillis
		total.MemoryMB += dnsProxyResourceLimit.MemoryMB
	}
	return ReservationCredit{CPUMillis: total.CPUMillis, MemoryMB: total.MemoryMB, DiskMB: environment.Resources.DiskMB}, nil
}

func (m *Manager) resourceHoldPath(id string) string {
	return filepath.Join(m.root, ".capacity-holds", id+".json")
}

func (m *Manager) readResourceHold(id string) (ResourceHold, error) {
	if !resourceHoldIDPattern.MatchString(id) {
		return ResourceHold{}, fmt.Errorf("%w: invalid capacity hold ID", ErrInvalid)
	}
	data, err := privateRegularFile(m.resourceHoldPath(id), 64<<10)
	if errors.Is(err, os.ErrNotExist) {
		return ResourceHold{}, ErrNotFound
	}
	if err != nil {
		return ResourceHold{}, err
	}
	var hold ResourceHold
	if err := json.Unmarshal(data, &hold); err != nil {
		return ResourceHold{}, err
	}
	if err := validateResourceHold(hold); err != nil || hold.ID != id {
		return ResourceHold{}, errors.Join(fmt.Errorf("invalid persisted capacity hold %s", id), err)
	}
	return hold, nil
}

func (m *Manager) activeResourceHolds() ([]ResourceHold, error) {
	dir := filepath.Join(m.root, ".capacity-holds")
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("capacity holds directory must be a private real directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var holds []ResourceHold
	for _, entry := range entries {
		id := strings.TrimSuffix(entry.Name(), ".json")
		if entry.Name() != id+".json" || !resourceHoldIDPattern.MatchString(id) {
			continue
		}
		hold, err := m.readResourceHold(id)
		if err != nil {
			return nil, err
		}
		if !time.Now().Before(hold.ExpiresAt) {
			if err := os.Remove(m.resourceHoldPath(id)); err != nil {
				return nil, fmt.Errorf("remove expired capacity hold: %w", err)
			}
			continue
		}
		holds = append(holds, hold)
	}
	return holds, nil
}

// CreateResourceHold atomically admits a complete plan before checkout.
func (m *Manager) CreateResourceHold(req ResourceHoldRequest) (ResourceHold, error) {
	if req.ExpiresInSeconds == 0 {
		req.ExpiresInSeconds = 1800
	}
	if req.ExpiresInSeconds < 60 || req.ExpiresInSeconds > 3600 {
		return ResourceHold{}, fmt.Errorf("%w: capacity hold duration must be 60–3600 seconds", ErrInvalid)
	}
	hold := ResourceHold{ID: req.ID, RootSlug: req.RootSlug, Environments: req.Environments,
		ExpiresAt: time.Now().UTC().Add(time.Duration(req.ExpiresInSeconds) * time.Second), ManagedDNS: m.dnsEnabled}
	if err := validateResourceHold(hold); err != nil {
		return ResourceHold{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, err := m.readResourceHold(req.ID)
	if err == nil {
		equal := existing.RootSlug == hold.RootSlug && existing.ManagedDNS == hold.ManagedDNS &&
			len(existing.Environments) == len(hold.Environments)
		for name, environment := range hold.Environments {
			equal = equal && existing.Environments[name] == environment
		}
		if equal && time.Now().Before(existing.ExpiresAt) {
			return existing, nil
		}
		return ResourceHold{}, fmt.Errorf("%w: capacity hold ID already used or expired", ErrConflict)
	}
	if !errors.Is(err, ErrNotFound) {
		return ResourceHold{}, err
	}
	status, err := m.resourceStatusLocked()
	if err != nil {
		return ResourceHold{}, err
	}
	installed, err := m.listLocked()
	if err != nil {
		return ResourceHold{}, err
	}
	holds, err := m.activeResourceHolds()
	if err != nil {
		return ResourceHold{}, err
	}
	var total ServiceLimit
	var disk int64
	for name, environment := range hold.Environments {
		for _, site := range installed {
			if site.Slug == environment.Slug {
				return ResourceHold{}, fmt.Errorf("%w: held slug already installed", ErrExists)
			}
		}
		for _, other := range holds {
			for _, reserved := range other.Environments {
				if reserved.Slug == environment.Slug {
					return ResourceHold{}, fmt.Errorf("%w: held slug already reserved", ErrExists)
				}
			}
		}
		credit, err := heldCredit(name, environment, hold.ManagedDNS)
		if err != nil {
			return ResourceHold{}, err
		}
		total.CPUMillis += credit.CPUMillis
		total.MemoryMB += credit.MemoryMB
		disk += credit.DiskMB
	}
	if m.maxEnvironments > 0 && status.EnvironmentSlotsUsed+int64(len(hold.Environments)) > m.maxEnvironments {
		return ResourceHold{}, ErrEnvironmentLimit
	}
	for name := range hold.Environments {
		if limit := m.environmentTypeLimits[name]; limit > 0 && status.EnvironmentTypeSlotsUsed[name]+1 > limit {
			return ResourceHold{}, fmt.Errorf("%w: %s environment limit reached", ErrEnvironmentLimit, name)
		}
		environment := hold.Environments[name]
		if err := m.admitHostingSize(status, name, environment.SizeID, environment.Resources, 1); err != nil {
			return ResourceHold{}, err
		}
	}
	if err := m.checkCapacity(status, total, disk); err != nil {
		return ResourceHold{}, err
	}
	if err := os.MkdirAll(filepath.Dir(m.resourceHoldPath(hold.ID)), 0700); err != nil {
		return ResourceHold{}, err
	}
	data, err := json.Marshal(hold)
	if err != nil {
		return ResourceHold{}, err
	}
	return hold, writePrivateFile(m.resourceHoldPath(hold.ID), data)
}

// ResourceHold returns only an active checkout reservation.
func (m *Manager) ResourceHold(id string) (ResourceHold, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	hold, err := m.readResourceHold(id)
	if err == nil && !time.Now().Before(hold.ExpiresAt) {
		return ResourceHold{}, fmt.Errorf("%w: capacity hold expired", ErrConflict)
	}
	return hold, err
}

// RenewResourceHold extends an active reservation without changing its identity or allocation.
func (m *Manager) RenewResourceHold(id string, renewal ResourceHoldRenewal) (ResourceHold, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	hold, err := m.readResourceHold(id)
	if err != nil {
		return ResourceHold{}, err
	}
	now := time.Now().UTC()
	if !now.Before(hold.ExpiresAt) {
		return ResourceHold{}, fmt.Errorf("%w: capacity hold expired", ErrConflict)
	}
	if renewal.ExpectedExpiresAt.IsZero() || renewal.ExpiresAt.IsZero() || !renewal.ExpiresAt.After(renewal.ExpectedExpiresAt) {
		return ResourceHold{}, fmt.Errorf("%w: capacity hold renewal requires a later expiry", ErrInvalid)
	}
	if hold.ExpiresAt.Equal(renewal.ExpiresAt) {
		return hold, nil
	}
	if !hold.ExpiresAt.Equal(renewal.ExpectedExpiresAt) {
		return ResourceHold{}, fmt.Errorf("%w: capacity hold expiry changed", ErrConflict)
	}
	if renewal.ExpiresAt.Before(now.Add(time.Minute)) || renewal.ExpiresAt.After(now.Add(time.Hour)) {
		return ResourceHold{}, fmt.Errorf("%w: capacity hold expiry must extend the current reservation and be within one hour", ErrInvalid)
	}
	hold.ExpiresAt = renewal.ExpiresAt.UTC()
	data, err := json.Marshal(hold)
	if err != nil {
		return ResourceHold{}, err
	}
	if err := writePrivateFile(m.resourceHoldPath(hold.ID), data); err != nil {
		return ResourceHold{}, err
	}
	return hold, nil
}

// ReleaseResourceHold frees only capacity not consumed by installed sites.
func (m *Manager) ReleaseResourceHold(id string) error {
	if !resourceHoldIDPattern.MatchString(id) {
		return fmt.Errorf("%w: invalid capacity hold ID", ErrInvalid)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	err := os.Remove(m.resourceHoldPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (m *Manager) admitHeldEnvironment(req Request) error {
	if req.ResourceHoldID == "" {
		holds, err := m.activeResourceHolds()
		if err != nil {
			return err
		}
		for _, hold := range holds {
			for _, environment := range hold.Environments {
				if environment.Slug == req.Slug {
					return fmt.Errorf("%w: slug is reserved by an active capacity hold", ErrConflict)
				}
			}
		}
		return m.admitEnvironmentResources(req.Environment, req.SizeID, *req.Resources)
	}
	hold, err := m.readResourceHold(req.ResourceHoldID)
	if err != nil {
		return err
	}
	name := req.Environment
	if name == "" {
		name = "development"
	}
	environment, found := hold.Environments[name]
	if !time.Now().Before(hold.ExpiresAt) || !found || environment.Slug != req.Slug ||
		environment.Resources != *req.Resources || environment.SizeID != req.SizeID || hold.ManagedDNS != m.dnsEnabled ||
		(req.Slug == hold.RootSlug && req.SourceSiteSlug != "") ||
		(req.Slug != hold.RootSlug && req.SourceSiteSlug != hold.RootSlug) {
		return fmt.Errorf("%w: request does not match an active capacity hold", ErrConflict)
	}
	status, err := m.resourceStatusLocked()
	if err != nil {
		return err
	}
	if m.maxEnvironments > 0 && status.EnvironmentSlotsUsed > m.maxEnvironments {
		return ErrEnvironmentLimit
	}
	if limit := m.environmentTypeLimits[name]; limit > 0 && status.EnvironmentTypeSlotsUsed[name] > limit {
		return fmt.Errorf("%w: %s environment limit reached", ErrEnvironmentLimit, name)
	}
	if err := m.admitHostingSize(status, name, environment.SizeID, environment.Resources, 0); err != nil {
		return err
	}
	credit, err := heldCredit(name, environment, hold.ManagedDNS)
	if err != nil {
		return err
	}
	status.Remaining.CPUMillis += credit.CPUMillis
	status.Remaining.MemoryMB += credit.MemoryMB
	status.DiskRemainingMB += credit.DiskMB
	return m.checkCapacity(status, ServiceLimit{credit.CPUMillis, credit.MemoryMB}, credit.DiskMB)
}
