package sites

import (
	"fmt"
	"reflect"
)

// ResourcePlan describes desired limits for all three environments.
type ResourcePlan map[string]ResourceAllocation

func defaultResourcePlan(environment string, allocation ResourceAllocation) ResourcePlan {
	plan := make(ResourcePlan, 3)
	for _, name := range []string{"development", "staging", "production"} {
		next := DefaultAllocation(name)
		next.WordPress, next.Database = allocation.WordPress, allocation.Database
		next.Setup, next.SSH, next.DiskMB = allocation.Setup, allocation.SSH, allocation.DiskMB
		if name == environment {
			next = allocation
		}
		plan[name] = next
	}
	return plan
}

func (p ResourcePlan) total() (ServiceLimit, int64, error) {
	var total ServiceLimit
	var disk int64
	if len(p) != 3 {
		return total, 0, fmt.Errorf("%w: a site resource plan must include development, staging and production", ErrInvalid)
	}
	for _, name := range []string{"development", "staging", "production"} {
		allocation, ok := p[name]
		if !ok {
			return total, 0, fmt.Errorf("%w: missing %s resource reservation", ErrInvalid, name)
		}
		limit, err := allocation.total(name)
		if err != nil {
			return total, 0, err
		}
		total.CPUMillis += limit.CPUMillis
		total.MemoryMB += limit.MemoryMB
		disk += allocation.DiskMB
	}
	return total, disk, nil
}

func allocationWithin(allocation, reserved ResourceAllocation, environment string) error {
	if _, err := allocation.total(environment); err != nil {
		return err
	}
	actual := []ServiceLimit{allocation.WordPress, allocation.Database, allocation.Setup, allocation.SSH, allocation.DevTools, allocation.Editor, allocation.TestDB}
	limits := []ServiceLimit{reserved.WordPress, reserved.Database, reserved.Setup, reserved.SSH, reserved.DevTools, reserved.Editor, reserved.TestDB}
	for i, limit := range limits {
		if actual[i].CPUMillis > limit.CPUMillis || actual[i].MemoryMB > limit.MemoryMB {
			return fmt.Errorf("%w: environment limits exceed its funded site reservation", ErrConflict)
		}
	}
	if allocation.DiskMB > reserved.DiskMB || allocation.DiskMB == 0 && reserved.DiskMB != 0 {
		return fmt.Errorf("%w: environment disk limits exceed its funded site reservation", ErrConflict)
	}
	return nil
}

func (m *Manager) maximumSites() int64 {
	if m.siteLimit > 0 {
		return m.siteLimit
	}
	if m.hostBudget == (ServiceLimit{}) {
		return 0
	}
	standard, _, _ := defaultResourcePlan("development", DefaultAllocation("development")).total()
	limit := min(m.hostBudget.CPUMillis/standard.CPUMillis, m.hostBudget.MemoryMB/standard.MemoryMB)
	return max(1, limit)
}

func (m *Manager) admitSiteResources(environment string, allocation ResourceAllocation, source string, plan ResourcePlan) (ResourcePlan, error) {
	return m.admitSiteResourcesWithPolicy(environment, allocation, source, plan, false)
}

func (m *Manager) admitSiteResourcesWithPolicy(environment string, allocation ResourceAllocation, source string, plan ResourcePlan, reserveAll bool) (ResourcePlan, error) {
	if _, err := allocation.total(environment); err != nil {
		return nil, err
	}
	status, err := m.resourceStatusLocked()
	if err != nil {
		return nil, err
	}
	if status.EnvironmentLimit != nil && status.EnvironmentsRegistered >= *status.EnvironmentLimit {
		return nil, fmt.Errorf("%w: the worker environment limit has been reached", ErrConflict)
	}
	if source != "" {
		if plan != nil {
			return nil, fmt.Errorf("%w: the root environment owns the site resource plan", ErrInvalid)
		}
		root, err := m.lifecycleRecord(source)
		if err != nil {
			return nil, err
		}
		if root.SourceSiteSlug != "" || root.ResourcePlan == nil {
			return nil, fmt.Errorf("%w: fund a complete site resource plan before adding an environment", ErrConflict)
		}
		if reserveAll && !root.ReserveAllEnvironments {
			return nil, fmt.Errorf("%w: reservation policy belongs to the root site", ErrInvalid)
		}
		if root.ReserveAllEnvironments {
			if err := allocationWithin(allocation, root.ResourcePlan[environment], environment); err != nil {
				return nil, err
			}
			return nil, m.assertReservationsWithinBudget()
		}
		need, _ := allocation.total(environment)
		if err := m.checkCapacity(status, need, allocation.DiskMB); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if plan == nil {
		plan = defaultResourcePlan(environment, allocation)
	}
	total, disk, err := plan.total()
	if err != nil {
		return nil, err
	}
	if err := allocationWithin(allocation, plan[environment], environment); err != nil {
		return nil, err
	}
	if !reserveAll {
		total, err = allocation.total(environment)
		if err != nil {
			return nil, err
		}
		disk = allocation.DiskMB
	}
	if status.SitesRemaining <= 0 {
		return nil, fmt.Errorf("%w: the worker site limit has been reached", ErrConflict)
	}
	if err := m.checkCapacity(status, total, disk); err != nil {
		return nil, err
	}
	return plan, nil
}

func (m *Manager) checkCapacity(status ResourceStatus, total ServiceLimit, disk int64) error {
	if !status.Configured {
		return fmt.Errorf("%w: host resource budget is not configured", ErrConflict)
	}
	if total.CPUMillis > status.Remaining.CPUMillis || total.MemoryMB > status.Remaining.MemoryMB {
		return ErrInsufficientResources
	}
	if disk > 0 && m.quota == nil {
		return fmt.Errorf("%w: disk quotas are unavailable", ErrConflict)
	}
	if disk > status.DiskRemainingMB {
		return ErrInsufficientResources
	}
	return nil
}

func (m *Manager) recordInstalledPlanLocked(rec record) error {
	if rec.SourceSiteSlug == "" {
		return nil
	}
	root, err := m.lifecycleRecord(rec.SourceSiteSlug)
	if err != nil {
		return err
	}
	if root.ReserveAllEnvironments || root.ResourcePlan == nil {
		return nil
	}
	root.ResourcePlan[environmentName(rec)] = rec.Resources
	return m.writeRecord(root)
}

// UpdateResourcePlan changes future allowances without changing running limits.
func (m *Manager) UpdateResourcePlan(slug string, expected, plan ResourcePlan) (Site, error) {
	return m.UpdateResourcePlanWithPolicy(slug, expected, plan, nil, nil)
}

func (m *Manager) UpdateResourcePlanWithPolicy(slug string, expected, plan ResourcePlan, expectedPolicy, policy *bool) (Site, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	root, err := m.lifecycleRecord(slug)
	if err != nil {
		return Site{}, err
	}
	if root.SourceSiteSlug != "" || !reflect.DeepEqual(root.ResourcePlan, expected) || expectedPolicy != nil && *expectedPolicy != root.ReserveAllEnvironments {
		return Site{}, fmt.Errorf("%w: the site reservation changed; refresh it before retrying", ErrConflict)
	}
	if err := m.syncConflictLocked(root); err != nil {
		return Site{}, err
	}
	next, nextDisk, err := plan.total()
	if err != nil {
		return Site{}, err
	}
	status, err := m.resourceStatusLocked()
	if err != nil {
		return Site{}, err
	}
	targetPolicy := root.ReserveAllEnvironments
	if policy != nil {
		targetPolicy = *policy
	}
	var old, installed ServiceLimit
	var oldDisk int64
	var installedDisk int64
	if root.ReserveAllEnvironments && root.ResourcePlan != nil {
		old, oldDisk, err = root.ResourcePlan.total()
		if err != nil {
			return Site{}, err
		}
	}
	existing, err := m.listLocked()
	if err != nil {
		return Site{}, err
	}
	for _, site := range existing {
		if site.Slug != slug && site.SourceSiteSlug != slug {
			continue
		}
		environment := site.Environment
		if environment == "" {
			environment = "development"
		}
		if err := allocationWithin(site.Resources, plan[environment], environment); err != nil {
			return Site{}, err
		}
		rec, err := m.readRecord(site.Slug)
		if err != nil {
			return Site{}, err
		}
		hybridRoot := root
		hybridRoot.ReserveAllEnvironments = false
		hybridCredit, err := reservationCredit(rec, hybridRoot)
		if err != nil {
			return Site{}, err
		}
		installed.CPUMillis += hybridCredit.CPUMillis
		installed.MemoryMB += hybridCredit.MemoryMB
		installedDisk += hybridCredit.DiskMB
		if !root.ReserveAllEnvironments || root.ResourcePlan == nil {
			credit, err := reservationCredit(rec, root)
			if err != nil {
				return Site{}, err
			}
			old.CPUMillis += credit.CPUMillis
			old.MemoryMB += credit.MemoryMB
			oldDisk += credit.DiskMB
		}
	}
	if !targetPolicy {
		next, nextDisk = installed, installedDisk
	}
	if !status.Configured || next.CPUMillis > status.Remaining.CPUMillis+old.CPUMillis || next.MemoryMB > status.Remaining.MemoryMB+old.MemoryMB {
		return Site{}, fmt.Errorf("%w: insufficient capacity for the complete site reservation", ErrConflict)
	}
	if nextDisk > 0 && m.quota == nil || nextDisk > status.DiskRemainingMB+oldDisk {
		return Site{}, fmt.Errorf("%w: insufficient disk quota capacity for the complete site reservation", ErrConflict)
	}
	root.ResourcePlan = plan
	root.ReserveAllEnvironments = targetPolicy
	if err := m.writeRecord(root); err != nil {
		return Site{}, err
	}
	return m.siteWithReservationLocked(root)
}
