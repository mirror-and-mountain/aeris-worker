package sites

import "fmt"

func (m *Manager) admitEnvironmentResources(environment, sizeID string, allocation ResourceAllocation) error {
	total, err := allocation.total(environment)
	if err != nil {
		return err
	}
	if m.dnsEnabled {
		total.CPUMillis += dnsProxyResourceLimit.CPUMillis
		total.MemoryMB += dnsProxyResourceLimit.MemoryMB
	}
	status, err := m.resourceStatusLocked()
	if err != nil {
		return err
	}
	if m.maxEnvironments > 0 && status.EnvironmentSlotsUsed >= m.maxEnvironments {
		return ErrEnvironmentLimit
	}
	if environment == "" {
		environment = "development"
	}
	if limit := m.environmentTypeLimits[environment]; limit > 0 && status.EnvironmentTypeSlotsUsed[environment] >= limit {
		return fmt.Errorf("%w: %s environment limit reached", ErrEnvironmentLimit, environment)
	}
	if err := m.admitHostingSize(status, environment, sizeID, allocation, 1); err != nil {
		return err
	}
	return m.checkCapacity(status, total, allocation.DiskMB)
}

func (m *Manager) admitHostingSize(status ResourceStatus, environment, id string, allocation ResourceAllocation, additional int64) error {
	if len(m.hostingSizePolicy) == 0 {
		return nil
	}
	rule, ok := m.hostingSizePolicy[environment][id]
	if !ok || rule.Resources != allocation {
		return fmt.Errorf("%w: hosting size identity or allocation does not match the worker policy", ErrConflict)
	}
	if rule.MaxEnvironments > 0 && status.HostingSizeSlotsUsed[environment][id]+additional > rule.MaxEnvironments {
		return fmt.Errorf("%w: %s/%s hosting size limit reached", ErrEnvironmentLimit, environment, id)
	}
	return nil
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
