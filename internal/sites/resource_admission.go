package sites

import "fmt"

func (m *Manager) admitEnvironmentResources(environment string, allocation ResourceAllocation) error {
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
	return m.checkCapacity(status, total, allocation.DiskMB)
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
