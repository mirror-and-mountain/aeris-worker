package sites

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// ServiceLimit is a hard Compose CPU and memory limit.
type ServiceLimit struct {
	CPUMillis int64 `json:"cpu_millis"`
	MemoryMB  int64 `json:"memory_mb"`
}

// ResourceAllocation reserves the maximum simultaneous use of every service.
type ResourceAllocation struct {
	WordPress ServiceLimit `json:"wordpress"`
	Database  ServiceLimit `json:"database"`
	Setup     ServiceLimit `json:"setup"`
	SSH       ServiceLimit `json:"ssh"`
	DevTools  ServiceLimit `json:"dev_tools"`
	Editor    ServiceLimit `json:"editor"`
	TestDB    ServiceLimit `json:"test_db"`
	DiskMB    int64        `json:"disk_mb"`
}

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
		WordPress: ServiceLimit{500, 512}, Database: ServiceLimit{500, 512},
		Setup: ServiceLimit{500, 512}, SSH: ServiceLimit{250, 256},
	}
	if environment == "" || environment == "development" {
		a.DevTools = ServiceLimit{500, 512}
		a.Editor = ServiceLimit{500, 512}
		a.TestDB = ServiceLimit{250, 256}
	}
	return a
}

func (a ResourceAllocation) total(environment string) (ServiceLimit, error) {
	if a.DiskMB < 0 || a.DiskMB > 1048576 {
		return ServiceLimit{}, fmt.Errorf("%w: disk limit must be between 0 and 1048576 MiB", ErrInvalid)
	}
	limits := []ServiceLimit{a.WordPress, a.Database, a.Setup, a.SSH}
	if environment == "" || environment == "development" {
		limits = append(limits, a.DevTools, a.Editor, a.TestDB)
	} else if a.DevTools != (ServiceLimit{}) || a.Editor != (ServiceLimit{}) || a.TestDB != (ServiceLimit{}) {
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
	HostID                 string        `json:"host_id"`
	Hostname               string        `json:"hostname,omitempty"`
	Configured             bool          `json:"configured"`
	Budget                 ServiceLimit  `json:"budget"`
	Reserved               ServiceLimit  `json:"reserved"`
	Remaining              ServiceLimit  `json:"remaining"`
	DiskQuota              bool          `json:"disk_quota_supported"`
	DiskBudgetMB           int64         `json:"disk_budget_mb"`
	DiskReservedMB         int64         `json:"disk_reserved_mb"`
	DiskRemainingMB        int64         `json:"disk_remaining_mb"`
	Error                  string        `json:"error,omitempty"`
	Capacity               *ServiceLimit `json:"capacity,omitempty"`
	Overhead               *ServiceLimit `json:"overhead,omitempty"`
	FullSiteReservations   bool          `json:"full_site_reservations"`
	HybridReservations     bool          `json:"hybrid_reservations"`
	SiteLimit              int64         `json:"site_limit"`
	SitesReserved          int64         `json:"sites_reserved"`
	SitesRemaining         int64         `json:"sites_remaining"`
	LegacySites            int64         `json:"legacy_sites"`
	EnvironmentsRegistered int64         `json:"environments_registered"`
	EnvironmentLimit       *int64        `json:"environment_limit"`
	EnvironmentsRemaining  *int64        `json:"environments_remaining"`
	SizeProfiles           SizeProfiles  `json:"size_profiles,omitempty"`
	SizePresets            string        `json:"size_presets,omitempty"`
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

func reservationCredit(rec, root record) (ReservationCredit, error) {
	environment := environmentName(rec)
	allocation := rec.Resources
	if root.ReserveAllEnvironments && root.ResourcePlan != nil {
		allocation = root.ResourcePlan[environment]
	}
	total, err := allocation.total(environment)
	if err != nil {
		return ReservationCredit{}, err
	}
	if !root.ReserveAllEnvironments && environment != "production" && rec.ConfirmedStopped && (rec.Status == "stopped" || rec.Status == "removed") {
		total = ServiceLimit{}
	}
	return ReservationCredit{total.CPUMillis, total.MemoryMB, allocation.DiskMB}, nil
}

func (m *Manager) siteWithReservationLocked(rec record) (Site, error) {
	root := rec
	if rec.SourceSiteSlug != "" {
		var err error
		root, err = m.readRecord(rec.SourceSiteSlug)
		if err != nil {
			return Site{}, err
		}
	}
	credit, err := reservationCredit(rec, root)
	if err != nil {
		return rec.Site, nil
	}
	site := rec.Site
	site.ReserveAllEnvironments = root.ReserveAllEnvironments
	site.ResourcePlan = root.ResourcePlan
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

func (m *Manager) ResourceStatus() (ResourceStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.resourceStatusLocked()
}

func (m *Manager) resourceStatusLocked() (ResourceStatus, error) {
	s := ResourceStatus{HostID: m.hostID, Hostname: m.hostname, Configured: m.hostBudget != (ServiceLimit{}), Budget: m.hostBudget, DiskQuota: m.quota != nil, DiskBudgetMB: m.diskBudgetMB,
		HybridReservations: true, SiteLimit: m.maximumSites(), SizeProfiles: cloneSizeProfiles(m.sizeProfiles), SizePresets: m.sizePresets}
	if m.hostCapacity != (ServiceLimit{}) {
		capacity, overhead := m.hostCapacity, m.hostOverhead
		s.Capacity, s.Overhead = &capacity, &overhead
	}
	sites, err := m.listLocked()
	if err != nil {
		return s, err
	}
	s.EnvironmentsRegistered = int64(len(sites))
	if m.environmentLimit != nil {
		limit := *m.environmentLimit
		remaining := max(int64(0), limit-s.EnvironmentsRegistered)
		s.EnvironmentLimit, s.EnvironmentsRemaining = &limit, &remaining
	}
	records := make(map[string]record, len(sites))
	for _, site := range sites {
		rec, err := m.readRecord(site.Slug)
		if err != nil {
			return s, err
		}
		records[site.Slug] = rec
		if rec.Resources.DiskMB > 0 {
			if m.quota == nil || rec.QuotaProjectID == 0 || rec.QuotaState != "active" {
				return s, fmt.Errorf("site %s has an unresolved disk quota reservation", site.Slug)
			}
			if err := m.quota.verify(rec.QuotaProjectID, rec.Resources.DiskMB, m.quotaDirectories(rec)); err != nil {
				return s, fmt.Errorf("verify site %s disk quota: %w", site.Slug, err)
			}
		}
	}
	for _, rec := range records {
		root := rec
		if rec.SourceSiteSlug != "" {
			var ok bool
			root, ok = records[rec.SourceSiteSlug]
			if !ok || root.SourceSiteSlug != "" || rec.ResourcePlan != nil {
				return s, fmt.Errorf("site %s has no valid root reservation", rec.Slug)
			}
		} else {
			s.SitesReserved++
			if rec.ResourcePlan == nil {
				s.LegacySites++
			}
		}
		environment := environmentName(rec)
		if root.ResourcePlan != nil {
			total, disk, err := root.ResourcePlan.total()
			if err != nil {
				return s, err
			}
			if root.ReserveAllEnvironments {
				if err := allocationWithin(rec.Resources, root.ResourcePlan[environment], environment); err != nil {
					return s, fmt.Errorf("site %s exceeds its reservation: %w", rec.Slug, err)
				}
			}
			if rec.SourceSiteSlug == "" {
				if root.ReserveAllEnvironments && disk > 0 && m.quota == nil {
					return s, fmt.Errorf("site %s has an unavailable disk quota reservation", rec.Slug)
				}
				if root.ReserveAllEnvironments {
					s.Reserved.CPUMillis += total.CPUMillis
					s.Reserved.MemoryMB += total.MemoryMB
					s.DiskReservedMB += disk
				}
			}
		}
		if !root.ReserveAllEnvironments || root.ResourcePlan == nil {
			credit, err := reservationCredit(rec, root)
			if err != nil {
				return s, fmt.Errorf("site %s has no valid resource reservation: %w", rec.Slug, err)
			}
			s.Reserved.CPUMillis += credit.CPUMillis
			s.Reserved.MemoryMB += credit.MemoryMB
			s.DiskReservedMB += credit.DiskMB
		}
	}
	s.Remaining.CPUMillis = s.Budget.CPUMillis - s.Reserved.CPUMillis
	s.Remaining.MemoryMB = s.Budget.MemoryMB - s.Reserved.MemoryMB
	s.DiskRemainingMB = s.DiskBudgetMB - s.DiskReservedMB
	s.SitesRemaining = s.SiteLimit - s.SitesReserved
	return s, nil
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
	uid, err := strconv.Atoi(m.siteUID)
	if err != nil {
		return err
	}
	gid, err := strconv.Atoi(m.siteGID)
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
	return []string{filepath.Join(dir, "files"), filepath.Join(dir, "database"), filepath.Join(dir, "editor-home"), filepath.Join(dir, "ssh-home")}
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
	root := rec
	if rec.SourceSiteSlug != "" {
		var err error
		root, err = m.lifecycleRecord(rec.SourceSiteSlug)
		if err != nil {
			return err
		}
	}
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
	credit, err := reservationCredit(rec, root)
	if err != nil {
		return err
	}
	need, err := rec.Resources.total(environmentName(rec))
	if err != nil {
		return err
	}
	return m.checkCapacity(status, ServiceLimit{need.CPUMillis - credit.CPUMillis, need.MemoryMB - credit.MemoryMB}, 0)
}

// UpdateResources changes a stopped environment's reservation before the next start.
func (m *Manager) UpdateResources(slug string, allocation ResourceAllocation) (Site, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return Site{}, err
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
	if allocation.DiskMB != rec.Resources.DiskMB && (allocation.DiskMB == 0 || rec.Resources.DiskMB == 0) {
		return Site{}, fmt.Errorf("%w: switching between quota-backed and unlimited storage requires migration", ErrConflict)
	}
	status, err := m.resourceStatusLocked()
	if err != nil {
		return Site{}, err
	}
	if !status.Configured {
		return Site{}, fmt.Errorf("%w: host resource budget is not configured", ErrConflict)
	}
	root := rec
	if rec.SourceSiteSlug != "" {
		root, err = m.lifecycleRecord(rec.SourceSiteSlug)
		if err != nil {
			return Site{}, err
		}
	}
	credit, err := reservationCredit(rec, root)
	if err != nil {
		return Site{}, err
	}
	if root.ReserveAllEnvironments && root.ResourcePlan != nil {
		environment := rec.Environment
		if environment == "" {
			environment = "development"
		}
		if err := allocationWithin(allocation, root.ResourcePlan[environment], environment); err != nil {
			return Site{}, err
		}
	} else if !status.Configured || next.CPUMillis > status.Remaining.CPUMillis+credit.CPUMillis ||
		next.MemoryMB > status.Remaining.MemoryMB+credit.MemoryMB {
		return Site{}, ErrInsufficientResources
	}
	if !root.ReserveAllEnvironments && allocation.DiskMB > status.DiskRemainingMB+credit.DiskMB {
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
	rec.Resources = allocation
	if !root.ReserveAllEnvironments && root.ResourcePlan != nil {
		root.ResourcePlan[environmentName(rec)] = allocation
		if root.Slug == rec.Slug {
			rec.ResourcePlan = root.ResourcePlan
		} else if err := m.writeRecord(root); err != nil {
			return Site{}, err
		}
	}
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
	if value := os.Getenv("AERIS_HOST_MAX_SITES"); value != "" {
		limit, err := strconv.ParseInt(value, 10, 64)
		if err != nil || limit <= 0 || limit > 100000 {
			return errors.New("AERIS_HOST_MAX_SITES must be an integer between 1 and 100000")
		}
		if cpu == "" || memory == "" {
			return errors.New("AERIS_HOST_MAX_SITES requires a configured CPU and memory budget")
		}
		m.siteLimit = limit
	}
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
