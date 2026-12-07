//go:build linux

package sites

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func constrainHostCapacity(cpu, memory int64) (int64, int64, error) {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return 0, 0, fmt.Errorf("inspect cgroup capacity: %w", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "0::") {
			path := strings.TrimPrefix(line, "0::")
			if !strings.HasPrefix(path, "/") || strings.Contains(path, "..") {
				break
			}
			return constrainCgroupV2("/sys/fs/cgroup", path, cpu, memory)
		}
	}
	return 0, 0, fmt.Errorf("cgroup v2 is required to validate host capacity")
}

func constrainCgroupV2(root, path string, cpu, memory int64) (int64, int64, error) {
	dir := filepath.Join(root, path)
	seenCPU, seenMemory := false, false
	for {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			return 0, 0, fmt.Errorf("cgroup directory is unavailable")
		}
		cpuData, cpuErr := os.ReadFile(filepath.Join(dir, "cpu.max"))
		memoryData, memoryErr := os.ReadFile(filepath.Join(dir, "memory.max"))
		if cpuErr != nil && !os.IsNotExist(cpuErr) || memoryErr != nil && !os.IsNotExist(memoryErr) {
			return 0, 0, fmt.Errorf("cannot read cgroup controllers at %s: cpu: %v; memory: %v", dir, cpuErr, memoryErr)
		}
		if cpuErr == nil {
			seenCPU = true
			parts := strings.Fields(string(cpuData))
			if len(parts) != 2 {
				return 0, 0, fmt.Errorf("invalid cgroup CPU limit")
			}
			if parts[0] != "max" {
				quota, err1 := strconv.ParseInt(parts[0], 10, 64)
				period, err2 := strconv.ParseInt(parts[1], 10, 64)
				if err1 != nil || err2 != nil || quota <= 0 || period <= 0 || quota > 1<<50 {
					return 0, 0, fmt.Errorf("invalid cgroup CPU limit")
				}
				if limit := quota * 1000 / period; limit < cpu {
					cpu = limit
				}
			}
		}
		if memoryErr == nil {
			seenMemory = true
			value := strings.TrimSpace(string(memoryData))
			if value != "max" {
				bytes, err := strconv.ParseInt(value, 10, 64)
				if err != nil || bytes <= 0 {
					return 0, 0, fmt.Errorf("invalid cgroup memory limit")
				}
				if limit := bytes / (1024 * 1024); limit < memory {
					memory = limit
				}
			}
		}
		if dir == root {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir || !strings.HasPrefix(parent+string(filepath.Separator), root+string(filepath.Separator)) {
			return 0, 0, fmt.Errorf("invalid cgroup path")
		}
		dir = parent
	}
	if !seenCPU || !seenMemory {
		return 0, 0, fmt.Errorf("cgroup CPU and memory controllers are required (path %s, cpu=%t memory=%t)", path, seenCPU, seenMemory)
	}
	return cpu, memory, nil
}
