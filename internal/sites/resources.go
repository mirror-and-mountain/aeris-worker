package sites

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func validReportedHostname(value string) bool {
	return value != "" && len(value) <= 255 && utf8.ValidString(value) &&
		strings.TrimSpace(value) == value && strings.IndexFunc(value, unicode.IsControl) == -1
}

func reportedHostname() (string, error) {
	if hostname := os.Getenv("AERIS_WORKER_HOSTNAME"); hostname != "" {
		if !validReportedHostname(hostname) {
			return "", errors.New("AERIS_WORKER_HOSTNAME must be a printable hostname of at most 255 bytes")
		}
		return hostname, nil
	}
	hostname, err := os.Hostname()
	if err != nil {
		log.Printf("worker hostname unavailable; omitting it from resource status: %v", err)
		return "", nil
	}
	if !validReportedHostname(hostname) {
		log.Print("worker hostname invalid; omitting it from resource status")
		return "", nil
	}
	return hostname, nil
}

func configuredEnvironmentLimit() (int64, error) {
	value := os.Getenv("AERIS_MAX_ENVIRONMENTS")
	if value == "" {
		return 0, nil
	}
	limit, err := strconv.ParseInt(value, 10, 64)
	if err != nil || limit < 0 || limit > 1000000 {
		return 0, errors.New("AERIS_MAX_ENVIRONMENTS must be an integer between 0 and 1000000")
	}
	return limit, nil
}

// EnvironmentTypeLimits maps environment types to their optional count limits.
type EnvironmentTypeLimits map[string]int64

// Validate rejects unknown environment types and out-of-range limits.
func (limits EnvironmentTypeLimits) Validate() error {
	for name, limit := range limits {
		if !validEnvironment(name) || limit < 0 || limit > 1000000 {
			return fmt.Errorf("invalid environment type limit for %q", name)
		}
	}
	return nil
}

func configuredEnvironmentTypeLimits() (EnvironmentTypeLimits, error) {
	limits := EnvironmentTypeLimits{}
	for _, name := range []string{"development", "staging", "production"} {
		key := "AERIS_MAX_" + strings.ToUpper(name) + "_ENVIRONMENTS"
		value := os.Getenv(key)
		if value == "" {
			continue
		}
		limit, err := strconv.ParseInt(value, 10, 64)
		if err != nil || limit < 0 || limit > 1000000 {
			return nil, fmt.Errorf("%s must be an integer between 0 and 1000000", key)
		}
		limits[name] = limit
	}
	return limits, nil
}

// HostingSizeRule binds a count limit to an exact catalog allocation.
type HostingSizeRule struct {
	MaxEnvironments int64              `json:"max_environments"`
	Resources       ResourceAllocation `json:"resources"`
}

// HostingSizePolicy maps environment types and size IDs to permitted allocations.
type HostingSizePolicy map[string]map[string]HostingSizeRule

// Validate rejects invalid size identities, allocations and count limits.
func (policy HostingSizePolicy) Validate() error {
	for environment, sizes := range policy {
		if !validEnvironment(environment) || len(sizes) == 0 || len(sizes) > 50 {
			return fmt.Errorf("invalid hosting size policy for %q", environment)
		}
		for id, rule := range sizes {
			if !hostingSizeIDPattern.MatchString(id) || rule.MaxEnvironments < 0 || rule.MaxEnvironments > 1000000 {
				return fmt.Errorf("invalid hosting size rule for %s/%s", environment, id)
			}
			if _, err := rule.Resources.total(environment); err != nil {
				return fmt.Errorf("invalid hosting size allocation for %s/%s: %w", environment, id, err)
			}
		}
	}
	return nil
}

// ParseHostingSizePolicy decodes a complete policy; an empty object disables it.
func ParseHostingSizePolicy(value string) (HostingSizePolicy, error) {
	if len(value) > 262144 {
		return nil, errors.New("hosting size policy is too large")
	}
	var policy HostingSizePolicy
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&policy); err != nil {
		return nil, fmt.Errorf("decode hosting size policy: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("hosting size policy must contain one JSON object")
	}
	if policy == nil {
		return nil, errors.New("hosting size policy must be a JSON object")
	}
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	return policy, nil
}

func configuredHostingSizePolicy() (HostingSizePolicy, error) {
	value := os.Getenv("AERIS_HOSTING_SIZE_POLICY")
	if value == "" {
		return nil, nil
	}
	policy, err := ParseHostingSizePolicy(value)
	if err != nil {
		return nil, fmt.Errorf("invalid AERIS_HOSTING_SIZE_POLICY: %w", err)
	}
	return policy, nil
}

// ServiceLimit is a hard Compose CPU and memory limit.
type ServiceLimit struct {
	CPUMillis int64 `json:"cpu_millis"`
	MemoryMB  int64 `json:"memory_mb"`
}

// ResourceAllocation reserves the maximum simultaneous use of every service.
type ResourceAllocation struct {
	App      ServiceLimit `json:"app"`
	Database ServiceLimit `json:"database"`
	Setup    ServiceLimit `json:"setup"`
	SSH      ServiceLimit `json:"ssh"`
	Editor   ServiceLimit `json:"editor"`
	TestDB   ServiceLimit `json:"test_db"`
	DiskMB   int64        `json:"disk_mb"`
}

var dnsProxyResourceLimit = ServiceLimit{100, 64}

func (a *ResourceAllocation) UnmarshalJSON(data []byte) error {
	type allocation ResourceAllocation
	var decoded allocation
	value := struct {
		*allocation
		DiskMB *int64 `json:"disk_mb"`
	}{allocation: &decoded}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return err
	}
	if value.DiskMB == nil {
		return errors.New("disk_mb must explicitly specify a disk limit or zero for unlimited")
	}
	*a = ResourceAllocation(decoded)
	a.DiskMB = *value.DiskMB
	return nil
}

func DefaultAllocation(environment string) ResourceAllocation {
	a := ResourceAllocation{
		App: ServiceLimit{500, 512}, Database: ServiceLimit{500, 512},
		Setup: ServiceLimit{500, 512}, SSH: ServiceLimit{250, 256},
	}
	if environment == "" || environment == "development" {
		// VS Code Remote runs in the development SSH sidecar.
		a.SSH = ServiceLimit{250, 512}
		a.Editor = ServiceLimit{500, 512}
		a.TestDB = ServiceLimit{250, 256}
	}
	return a
}

// runtimeLimits returns the container limits applied to each Compose service,
// keyed by the AERIS_<SERVICE> variable stem. Setup only runs during first
// provisioning, before the application starts, so its reserved share is lent to
// the application without changing the environment's reservation.
func (a ResourceAllocation) runtimeLimits() map[string]ServiceLimit {
	limits := map[string]ServiceLimit{
		"APP": a.App, "DATABASE": a.Database, "SETUP": a.Setup,
		"SSH": a.SSH, "EDITOR": a.Editor, "TEST_DB": a.TestDB,
	}
	for name, limit := range limits {
		if limit == (ServiceLimit{}) {
			limits[name] = ServiceLimit{10, 16}
		}
	}
	if a.App != (ServiceLimit{}) && a.Setup != (ServiceLimit{}) {
		limits["APP"] = ServiceLimit{a.App.CPUMillis + a.Setup.CPUMillis, a.App.MemoryMB + a.Setup.MemoryMB}
	}
	return limits
}

func (a ResourceAllocation) total(environment string) (ServiceLimit, error) {
	if a.DiskMB < 0 || a.DiskMB > 1048576 {
		return ServiceLimit{}, fmt.Errorf("%w: disk limit must be between 0 and 1048576 MiB", ErrInvalid)
	}
	limits := []ServiceLimit{a.App, a.Database, a.Setup, a.SSH}
	if environment == "" || environment == "development" {
		limits = append(limits, a.Editor, a.TestDB)
	} else if a.Editor != (ServiceLimit{}) || a.TestDB != (ServiceLimit{}) {
		return ServiceLimit{}, fmt.Errorf("%w: development-only services cannot be allocated outside development", ErrInvalid)
	}
	var result ServiceLimit
	for _, l := range limits {
		if l.CPUMillis < 10 || l.CPUMillis > 1000000 || l.MemoryMB < 16 || l.MemoryMB > 1048576 {
			return ServiceLimit{}, fmt.Errorf("%w: each service requires a positive bounded CPU and memory limit", ErrInvalid)
		}
		result.CPUMillis += l.CPUMillis
		result.MemoryMB += l.MemoryMB
	}
	return result, nil
}

type ResourceStatus struct {
	HostID                         string                      `json:"host_id"`
	Hostname                       string                      `json:"hostname,omitempty"`
	Configured                     bool                        `json:"configured"`
	Budget                         ServiceLimit                `json:"budget"`
	Reserved                       ServiceLimit                `json:"reserved"`
	Remaining                      ServiceLimit                `json:"remaining"`
	DiskQuota                      bool                        `json:"disk_quota_supported"`
	DiskBudgetMB                   int64                       `json:"disk_budget_mb"`
	DiskReservedMB                 int64                       `json:"disk_reserved_mb"`
	DiskRemainingMB                int64                       `json:"disk_remaining_mb"`
	Error                          string                      `json:"error,omitempty"`
	Capacity                       *ServiceLimit               `json:"capacity,omitempty"`
	Overhead                       *ServiceLimit               `json:"overhead,omitempty"`
	NewEnvironmentOverhead         ServiceLimit                `json:"new_environment_overhead"`
	EnvironmentReservations        bool                        `json:"environment_reservations"`
	EnvironmentsRegistered         int64                       `json:"environments_registered"`
	EnvironmentLimitSupported      bool                        `json:"environment_limit_supported"`
	MaxEnvironments                int64                       `json:"max_environments"`
	EnvironmentSlotsUsed           int64                       `json:"environment_slots_used"`
	EnvironmentTypeLimitsSupported bool                        `json:"environment_type_limits_supported"`
	EnvironmentTypeLimits          EnvironmentTypeLimits       `json:"environment_type_limits"`
	EnvironmentTypeSlotsUsed       map[string]int64            `json:"environment_type_slots_used"`
	HostingSizePolicySupported     bool                        `json:"hosting_size_policy_supported"`
	HostingSizePolicy              HostingSizePolicy           `json:"hosting_size_policy,omitempty"`
	HostingSizeSlotsUsed           map[string]map[string]int64 `json:"hosting_size_slots_used,omitempty"`
	ResourceHoldsSupported         bool                        `json:"resource_holds_supported"`
	HeldCapacity                   ReservationCredit           `json:"held_capacity"`
}

// ReservationCredit is the capacity already charged for an installed environment.
type ReservationCredit struct {
	CPUMillis int64 `json:"cpu_millis"`
	MemoryMB  int64 `json:"memory_mb"`
	DiskMB    int64 `json:"disk_mb"`
}

func environmentName(rec record) string {
	if rec.Environment == "" {
		return "development"
	}
	return rec.Environment
}

func reservationCredit(rec record) (ReservationCredit, error) {
	environment := environmentName(rec)
	allocation := rec.Resources
	total, err := allocation.total(environment)
	if err != nil {
		return ReservationCredit{}, err
	}
	if rec.DNSProxyEnabled {
		total.CPUMillis += dnsProxyResourceLimit.CPUMillis
		total.MemoryMB += dnsProxyResourceLimit.MemoryMB
	}
	return ReservationCredit{total.CPUMillis, total.MemoryMB, allocation.DiskMB}, nil
}

func (m *Manager) siteWithReservationLocked(rec record) (Site, error) {
	site := rec.Site
	overhead := ServiceLimit{}
	if rec.DNSProxyEnabled {
		overhead = dnsProxyResourceLimit
	}
	site.ResourceOverhead = &overhead
	if rec.Demo != nil {
		site.IsDemo = true
		site.DemoExpiresAt = rec.Demo.ExpiresAt
		site.DemoProvisionBy = &rec.Demo.ProvisionDeadline
	}
	credit, err := reservationCredit(rec)
	if err != nil {
		return site, nil
	}
	site.ReservedResources = &credit
	return site, nil
}

type quotaBackend interface {
	nextID(map[uint32]bool) (uint32, error)
	prepare(uint32, int64, []string) error
	assignDirectory(uint32, string) error
	verify(uint32, int64, []string) error
	resize(uint32, int64, int64, []string) error
	clear(uint32, int64) error
	close() error
}

// ValidateConfiguredBudgetLocked checks existing reservations while the worker is stopped.
func ValidateConfiguredBudgetLocked(lock *WorkerDataLock, budget ServiceLimit, maxEnvironments int64, typeLimits EnvironmentTypeLimits, siteIDStart, siteIDEnd uint32, sizePolicy HostingSizePolicy) (err error) {
	if lock == nil || lock.file == nil {
		return errors.New("a live worker data lock is required")
	}
	identities, _, err := readSiteIdentities(lock.root, siteIDStart, siteIDEnd)
	if err != nil {
		return fmt.Errorf("inspect site identity state: %w", err)
	}
	quota, diskBudget, err := configureDiskQuota(lock.root)
	if err != nil {
		return fmt.Errorf("inspect disk quota configuration: %w", err)
	}
	if quota != nil {
		defer func() { err = errors.Join(err, quota.close()) }()
	}
	if maxEnvironments < 0 || maxEnvironments > 1000000 {
		return errors.New("maximum environments must be between 0 and 1000000")
	}
	if err := typeLimits.Validate(); err != nil {
		return err
	}
	if err := sizePolicy.Validate(); err != nil {
		return err
	}
	manager := &Manager{root: lock.root, hostBudget: budget, maxEnvironments: maxEnvironments, environmentTypeLimits: typeLimits, hostingSizePolicy: sizePolicy, quota: quota, diskBudgetMB: diskBudget, identities: identities}
	status, err := manager.resourceStatusLocked()
	if err != nil {
		return fmt.Errorf("inspect existing reservations: %w", err)
	}
	if status.Remaining.CPUMillis < 0 || status.Remaining.MemoryMB < 0 {
		return errors.New("site budget cannot be reduced below existing reservations")
	}
	if maxEnvironments > 0 && status.EnvironmentSlotsUsed > maxEnvironments {
		return errors.New("maximum environments cannot be reduced below installed and held environments")
	}
	for name, limit := range typeLimits {
		if limit > 0 && status.EnvironmentTypeSlotsUsed[name] > limit {
			return fmt.Errorf("maximum %s environments cannot be reduced below installed and held environments", name)
		}
	}
	for environment, sizes := range sizePolicy {
		for id, rule := range sizes {
			if rule.MaxEnvironments > 0 && status.HostingSizeSlotsUsed[environment][id] > rule.MaxEnvironments {
				return fmt.Errorf("maximum %s/%s environments cannot be reduced below installed and held environments", environment, id)
			}
		}
	}
	return nil
}

func (m *Manager) ResourceStatus() (ResourceStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.resourceStatusLocked()
}

func (m *Manager) resourceStatusLocked() (ResourceStatus, error) {
	s := ResourceStatus{HostID: m.hostID, Hostname: m.hostname, Configured: m.hostBudget != (ServiceLimit{}), Budget: m.hostBudget, DiskQuota: m.quota != nil, DiskBudgetMB: m.diskBudgetMB,
		EnvironmentReservations: true, ResourceHoldsSupported: true, EnvironmentLimitSupported: true, MaxEnvironments: m.maxEnvironments,
		EnvironmentTypeLimitsSupported: true, EnvironmentTypeLimits: EnvironmentTypeLimits{"development": m.environmentTypeLimits["development"], "staging": m.environmentTypeLimits["staging"], "production": m.environmentTypeLimits["production"]},
		EnvironmentTypeSlotsUsed: map[string]int64{"development": 0, "staging": 0, "production": 0}, HostingSizePolicySupported: true}
	if m.dnsEnabled {
		s.NewEnvironmentOverhead = dnsProxyResourceLimit
	}
	if len(m.hostingSizePolicy) > 0 {
		s.HostingSizePolicy = m.hostingSizePolicy
		s.HostingSizeSlotsUsed = make(map[string]map[string]int64, len(m.hostingSizePolicy))
		for environment, sizes := range m.hostingSizePolicy {
			s.HostingSizeSlotsUsed[environment] = make(map[string]int64, len(sizes))
			for id := range sizes {
				s.HostingSizeSlotsUsed[environment][id] = 0
			}
		}
	}
	if m.hostCapacity != (ServiceLimit{}) {
		capacity, overhead := m.hostCapacity, m.hostOverhead
		s.Capacity, s.Overhead = &capacity, &overhead
	}
	sites, err := m.listLocked()
	if err != nil {
		return s, err
	}
	s.EnvironmentsRegistered = int64(len(sites))
	s.EnvironmentSlotsUsed = s.EnvironmentsRegistered
	for _, site := range sites {
		rec, err := m.readRecord(site.Slug)
		if err != nil {
			return s, err
		}
		name := environmentName(rec)
		if !validEnvironment(name) {
			return s, fmt.Errorf("site %s has an invalid environment type", site.Slug)
		}
		s.EnvironmentTypeSlotsUsed[name]++
		if err := m.countHostingSize(&s, name, rec.SizeID); err != nil {
			return s, fmt.Errorf("site %s: %w", site.Slug, err)
		}
		if rec.Resources.DiskMB > 0 {
			if m.quota == nil || rec.QuotaProjectID == 0 || rec.QuotaState != "active" {
				return s, fmt.Errorf("site %s has an unresolved disk quota reservation", site.Slug)
			}
			if err := m.quota.verify(rec.QuotaProjectID, rec.Resources.DiskMB, m.quotaDirectories(rec)); err != nil {
				return s, fmt.Errorf("verify site %s disk quota: %w", site.Slug, err)
			}
		}
		credit, err := reservationCredit(rec)
		if err != nil {
			return s, fmt.Errorf("site %s has no valid resource reservation: %w", rec.Slug, err)
		}
		s.Reserved.CPUMillis += credit.CPUMillis
		s.Reserved.MemoryMB += credit.MemoryMB
		s.DiskReservedMB += credit.DiskMB
	}
	holds, err := m.activeResourceHolds()
	if err != nil {
		return s, err
	}
	for _, hold := range holds {
		for name, environment := range hold.Environments {
			credit, err := heldCredit(name, environment, hold.ManagedDNS)
			if err != nil {
				return s, err
			}
			installedEnvironment := false
			for _, site := range sites {
				if site.Slug == environment.Slug {
					installedEnvironment = true
					rec, err := m.readRecord(site.Slug)
					if err != nil {
						return s, err
					}
					if rec.ResourceHoldID != hold.ID || environmentName(rec) != name || rec.SizeID != environment.SizeID || rec.Resources != environment.Resources {
						return s, fmt.Errorf("capacity hold %s conflicts with an installed environment", hold.ID)
					}
					installed, err := reservationCredit(rec)
					if err != nil {
						return s, err
					}
					credit.CPUMillis = max(0, credit.CPUMillis-installed.CPUMillis)
					credit.MemoryMB = max(0, credit.MemoryMB-installed.MemoryMB)
					credit.DiskMB = max(0, credit.DiskMB-installed.DiskMB)
				}
			}
			if !installedEnvironment {
				s.EnvironmentSlotsUsed++
				s.EnvironmentTypeSlotsUsed[name]++
				if err := m.countHostingSize(&s, name, environment.SizeID); err != nil {
					return s, fmt.Errorf("capacity hold %s: %w", hold.ID, err)
				}
			}
			s.HeldCapacity.CPUMillis += credit.CPUMillis
			s.HeldCapacity.MemoryMB += credit.MemoryMB
			s.HeldCapacity.DiskMB += credit.DiskMB
		}
	}
	s.Reserved.CPUMillis += s.HeldCapacity.CPUMillis
	s.Reserved.MemoryMB += s.HeldCapacity.MemoryMB
	s.DiskReservedMB += s.HeldCapacity.DiskMB
	s.Remaining.CPUMillis = s.Budget.CPUMillis - s.Reserved.CPUMillis
	s.Remaining.MemoryMB = s.Budget.MemoryMB - s.Reserved.MemoryMB
	s.DiskRemainingMB = s.DiskBudgetMB - s.DiskReservedMB
	return s, nil
}

func (m *Manager) countHostingSize(status *ResourceStatus, environment, id string) error {
	if len(m.hostingSizePolicy) == 0 {
		return nil
	}
	if _, ok := m.hostingSizePolicy[environment][id]; !ok {
		return fmt.Errorf("%w: environment has no recognized hosting size identity", ErrConflict)
	}
	status.HostingSizeSlotsUsed[environment][id]++
	return nil
}

func (m *Manager) reserveQuotaProject(allocation ResourceAllocation) (uint32, error) {
	if allocation.DiskMB == 0 {
		return 0, nil
	}
	if m.quota == nil {
		return 0, fmt.Errorf("%w: disk quotas are unavailable", ErrConflict)
	}
	sites, err := m.listLocked()
	if err != nil {
		return 0, err
	}
	reserved := make(map[uint32]bool)
	for _, site := range sites {
		rec, err := m.readRecord(site.Slug)
		if err != nil {
			return 0, err
		}
		if rec.QuotaProjectID != 0 {
			reserved[rec.QuotaProjectID] = true
		}
	}
	return m.quota.nextID(reserved)
}

func (m *Manager) applyQuotaReservation(rec *record) error {
	if rec.Resources.DiskMB == 0 {
		return nil
	}
	dirs := m.quotaDirectories(*rec)
	siteUID, siteGID := m.runtimeIDs(*rec)
	uid, err := strconv.Atoi(siteUID)
	if err != nil {
		return err
	}
	gid, err := strconv.Atoi(siteGID)
	if err != nil {
		return err
	}
	for i, path := range dirs {
		if i != 0 {
			if err := os.Mkdir(path, 0700); err != nil {
				return err
			}
		}
		if i != 1 {
			if err := os.Chown(path, uid, gid); err != nil {
				return err
			}
		}
	}
	if err := m.quota.prepare(rec.QuotaProjectID, rec.Resources.DiskMB, dirs); err != nil {
		return err
	}
	rec.QuotaState = "active"
	return m.writeRecord(*rec)
}

func (m *Manager) quotaDirectories(rec record) []string {
	dir := filepath.Join(m.root, rec.Slug)
	directories := []string{filepath.Join(dir, "files"), filepath.Join(dir, "database"), filepath.Join(dir, "editor-home"), filepath.Join(dir, "ssh-home")}
	for _, name := range rec.RetainedDatabases {
		directories = append(directories, filepath.Join(dir, name))
	}
	return directories
}

func (m *Manager) assertReservationsWithinBudget() error {
	status, err := m.resourceStatusLocked()
	if err != nil {
		return err
	}
	if !status.Configured {
		return fmt.Errorf("%w: existing reservations exceed the configured host budget", ErrConflict)
	}
	if status.Remaining.CPUMillis < 0 || status.Remaining.MemoryMB < 0 || status.DiskRemainingMB < 0 {
		return ErrInsufficientResources
	}
	return nil
}

func (m *Manager) admitStartLocked(rec record) error {
	status, err := m.resourceStatusLocked()
	if err != nil {
		return err
	}
	if !status.Configured {
		return fmt.Errorf("%w: existing reservations exceed the configured host budget", ErrConflict)
	}
	if status.Remaining.CPUMillis < 0 || status.Remaining.MemoryMB < 0 || status.DiskRemainingMB < 0 {
		return ErrInsufficientResources
	}
	credit, err := reservationCredit(rec)
	if err != nil {
		return err
	}
	need, err := rec.Resources.total(environmentName(rec))
	if err != nil {
		return err
	}
	if rec.DNSProxyEnabled {
		need.CPUMillis += dnsProxyResourceLimit.CPUMillis
		need.MemoryMB += dnsProxyResourceLimit.MemoryMB
	}
	if rec.ResourceHoldID != "" {
		hold, err := m.readResourceHold(rec.ResourceHoldID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if err == nil && time.Now().Before(hold.ExpiresAt) {
			environment, found := hold.Environments[environmentName(rec)]
			if !found || environment.Slug != rec.Slug || environment.SizeID != rec.SizeID || environment.Resources != rec.Resources {
				return fmt.Errorf("%w: environment differs from its active checkout hold", ErrConflict)
			}
			held, err := heldCredit(environmentName(rec), environment, hold.ManagedDNS)
			if err != nil {
				return err
			}
			credit.CPUMillis = max(credit.CPUMillis, held.CPUMillis)
			credit.MemoryMB = max(credit.MemoryMB, held.MemoryMB)
		}
	}
	return m.checkCapacity(status, ServiceLimit{need.CPUMillis - credit.CPUMillis, need.MemoryMB - credit.MemoryMB}, 0)
}

// UpdateResources changes a stopped environment's reservation before the next start.
func (m *Manager) UpdateResources(slug string, allocation ResourceAllocation) (Site, error) {
	return m.updateResources(slug, allocation, "", false)
}

// UpdateHostingSize atomically changes a stopped environment's size and allocation.
func (m *Manager) UpdateHostingSize(slug, sizeID string, allocation ResourceAllocation) (Site, error) {
	if !hostingSizeIDPattern.MatchString(sizeID) {
		return Site{}, fmt.Errorf("%w: invalid hosting size ID", ErrInvalid)
	}
	return m.updateResources(slug, allocation, sizeID, true)
}

func (m *Manager) updateResources(slug string, allocation ResourceAllocation, sizeID string, explicitSize bool) (Site, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return Site{}, err
	}
	if len(m.hostingSizePolicy) > 0 && !explicitSize && rec.Resources != allocation {
		return Site{}, fmt.Errorf("%w: changing resources requires a verified hosting size", ErrConflict)
	}
	if rec.ResourceHoldID != "" {
		hold, err := m.readResourceHold(rec.ResourceHoldID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return Site{}, err
		}
		if err == nil && time.Now().Before(hold.ExpiresAt) {
			return Site{}, fmt.Errorf("%w: release the active checkout hold before resizing its environment", ErrConflict)
		}
	}
	if err := m.syncConflictLocked(rec); err != nil {
		return Site{}, err
	}
	if rec.Status != "stopped" && rec.Status != "removed" {
		return Site{}, fmt.Errorf("%w: stop the environment before changing its resources", ErrConflict)
	}
	observed, err := m.inspectRuntimeLocked(rec, false)
	if err != nil {
		return Site{}, errors.Join(err, m.clearStopConfirmationLocked(rec))
	}
	if observed.Status != "stopped" && observed.Status != "removed" {
		rec.Site, rec.ConfirmedStopped = observed, false
		return Site{}, errors.Join(fmt.Errorf("%w: environment containers are not stopped", ErrConflict), m.writeRecord(rec))
	}
	next, err := allocation.total(rec.Environment)
	if err != nil {
		return Site{}, err
	}
	if rec.DNSProxyEnabled {
		next.CPUMillis += dnsProxyResourceLimit.CPUMillis
		next.MemoryMB += dnsProxyResourceLimit.MemoryMB
	}
	if allocation.DiskMB != rec.Resources.DiskMB && (allocation.DiskMB == 0 || rec.Resources.DiskMB == 0) {
		return Site{}, fmt.Errorf("%w: switching between quota-backed and unlimited storage requires migration", ErrConflict)
	}
	status, err := m.resourceStatusLocked()
	if err != nil {
		return Site{}, err
	}
	if explicitSize {
		additional := int64(0)
		if sizeID != rec.SizeID {
			additional = 1
		}
		if err := m.admitHostingSize(status, environmentName(rec), sizeID, allocation, additional); err != nil {
			return Site{}, err
		}
	}
	if !status.Configured {
		return Site{}, fmt.Errorf("%w: host resource budget is not configured", ErrConflict)
	}
	credit, err := reservationCredit(rec)
	if err != nil {
		return Site{}, err
	}
	if next.CPUMillis > status.Remaining.CPUMillis+credit.CPUMillis ||
		next.MemoryMB > status.Remaining.MemoryMB+credit.MemoryMB {
		return Site{}, ErrInsufficientResources
	}
	if allocation.DiskMB > status.DiskRemainingMB+credit.DiskMB {
		return Site{}, ErrInsufficientResources
	}
	if allocation.DiskMB != rec.Resources.DiskMB {
		rec.QuotaState = "updating"
		if err := m.writeRecord(rec); err != nil {
			return Site{}, err
		}
		if err := m.quota.resize(rec.QuotaProjectID, rec.Resources.DiskMB, allocation.DiskMB, m.quotaDirectories(rec)); err != nil {
			return Site{}, fmt.Errorf("disk quota update is uncertain; inspect before recovery: %w", err)
		}
		rec.QuotaState = "active"
	}
	rec.Status = observed.Status
	rec.ConfirmedStopped = true
	if explicitSize {
		rec.SizeID = sizeID
	} else if rec.Resources != allocation {
		rec.SizeID = ""
	}
	rec.Resources = allocation
	if err := m.writeRecord(rec); err != nil {
		return Site{}, err
	}
	return m.siteWithReservationLocked(rec)
}

func hostIdentity(root string) (string, error) {
	path := filepath.Join(root, ".host-id")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		id, err := randomHex(16)
		if err != nil {
			return "", err
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return "", err
		}
		_, writeErr := f.WriteString(id + "\n")
		err = errors.Join(writeErr, f.Sync(), f.Close())
		if err != nil {
			return "", err
		}
		return id, nil
	}
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(data))
	if len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		return "", errors.New("invalid host identity")
	}
	return id, nil
}

func (m *Manager) configureHostBudget() error {
	cpu, memory := os.Getenv("AERIS_HOST_CPU_MILLIS"), os.Getenv("AERIS_HOST_MEMORY_MB")
	if cpu == "" && memory == "" {
		return nil
	}
	c, errC := strconv.ParseInt(cpu, 10, 64)
	mem, errM := strconv.ParseInt(memory, 10, 64)
	if errC != nil || errM != nil || c <= 0 || mem <= 0 {
		return errors.New("set both AERIS_HOST_CPU_MILLIS and AERIS_HOST_MEMORY_MB to positive integers")
	}
	ctx, cancel := context.WithTimeout(m.ctx, 10*time.Second)
	defer cancel()
	var output bytes.Buffer
	if err := m.runner.Run(ctx, m.engine, []string{"info", "--format", "{{json .}}"}, os.Environ(), &output); err != nil {
		return fmt.Errorf("inspect container host capacity: %w", err)
	}
	host, err := InspectHostCapacity(output.Bytes())
	if err != nil {
		return err
	}
	budget := ServiceLimit{c, mem}
	if err := host.ValidateBudget(budget); err != nil {
		return err
	}
	m.hostBudget, m.hostCapacity, m.hostOverhead = budget, host.Capacity, host.Overhead
	return nil
}

// HostCapacity describes effective container-host resources and required headroom.
type HostCapacity struct {
	Capacity ServiceLimit
	Overhead ServiceLimit
}

// Usable returns the maximum site budget after required host headroom.
func (h HostCapacity) Usable() ServiceLimit {
	return ServiceLimit{h.Capacity.CPUMillis - h.Overhead.CPUMillis, h.Capacity.MemoryMB - h.Overhead.MemoryMB}
}

// ValidateBudget applies the same admission boundaries during installation and startup.
func (h HostCapacity) ValidateBudget(budget ServiceLimit) error {
	if budget.CPUMillis <= 0 || budget.MemoryMB <= 0 {
		return errors.New("CPU and memory budgets must be positive integers")
	}
	usable := h.Usable()
	if budget.CPUMillis > usable.CPUMillis || budget.MemoryMB > usable.MemoryMB {
		return fmt.Errorf("host budget exceeds container capacity after reserved overhead (maximum %dm CPU / %d MiB)", usable.CPUMillis, usable.MemoryMB)
	}
	return nil
}

// InspectHostCapacity validates daemon enforcement and enclosing Linux cgroup limits.
func InspectHostCapacity(data []byte) (HostCapacity, error) {
	var info struct {
		NCPU        int64 `json:"NCPU"`
		MemTotal    int64 `json:"MemTotal"`
		MemoryLimit bool  `json:"MemoryLimit"`
		CPUQuota    bool  `json:"CpuCfsQuota"`
		Host        struct {
			CPUs              int64    `json:"cpus"`
			MemTotal          int64    `json:"memTotal"`
			CgroupControllers []string `json:"cgroupControllers"`
		} `json:"host"`
	}
	if json.Unmarshal(data, &info) != nil {
		return HostCapacity{}, errors.New("cannot decode container host capacity")
	}
	if info.NCPU == 0 {
		info.NCPU, info.MemTotal = info.Host.CPUs, info.Host.MemTotal
		for _, controller := range info.Host.CgroupControllers {
			info.MemoryLimit = info.MemoryLimit || controller == "memory"
			info.CPUQuota = info.CPUQuota || controller == "cpu"
		}
	}
	if info.NCPU <= 0 || info.MemTotal <= 0 || !info.MemoryLimit || !info.CPUQuota {
		return HostCapacity{}, errors.New("container host capacity or CPU/memory enforcement is unavailable")
	}
	availableCPU, availableMemory := info.NCPU*1000, info.MemTotal/(1024*1024)
	availableCPU, availableMemory, err := constrainHostCapacity(availableCPU, availableMemory)
	if err != nil {
		return HostCapacity{}, err
	}
	cpuOverhead, memoryOverhead := availableCPU/10, availableMemory/10
	if cpuOverhead < 250 {
		cpuOverhead = 250
	}
	if memoryOverhead < 256 {
		memoryOverhead = 256
	}
	host := HostCapacity{Capacity: ServiceLimit{availableCPU, availableMemory}, Overhead: ServiceLimit{cpuOverhead, memoryOverhead}}
	if host.Usable().CPUMillis <= 0 || host.Usable().MemoryMB <= 0 {
		return HostCapacity{}, errors.New("container host has insufficient capacity after reserved overhead")
	}
	return host, nil
}
