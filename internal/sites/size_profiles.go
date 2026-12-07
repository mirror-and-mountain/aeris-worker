package sites

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

// SizeProfiles contains optional advertised resource plans, not admission policy.
type SizeProfiles map[string]ResourcePlan

func profileObject(data []byte, allowed []string) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return nil, errors.New("expected a JSON object")
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		token, err = decoder.Token()
		if err != nil {
			return nil, errors.New("invalid object key")
		}
		key, ok := token.(string)
		if !ok {
			return nil, errors.New("invalid object key")
		}
		known := false
		for _, name := range allowed {
			if key == name {
				known = true
				break
			}
		}
		if !known {
			return nil, errors.New("unknown field")
		}
		if _, exists := fields[key]; exists {
			return nil, fmt.Errorf("duplicate field %s", key)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, errors.New("invalid JSON value")
		}
		fields[key] = value
	}
	if token, err = decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, errors.New("invalid JSON object")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("unexpected data after JSON object")
	}
	return fields, nil
}

func requiredProfileObject(data []byte, names []string) (map[string]json.RawMessage, error) {
	fields, err := profileObject(data, names)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if _, ok := fields[name]; !ok {
			return nil, fmt.Errorf("missing field %s", name)
		}
	}
	return fields, nil
}

func profileInteger(data json.RawMessage) (int64, error) {
	var value int64
	if len(data) == 0 || bytes.Equal(bytes.TrimSpace(data), []byte("null")) || json.Unmarshal(data, &value) != nil {
		return 0, errors.New("must be an integer")
	}
	return value, nil
}

func parseProfileAllocation(data []byte, environment string) (ResourceAllocation, error) {
	names := []string{"wordpress", "database", "setup", "ssh", "dev_tools", "editor", "test_db", "disk_mb"}
	fields, err := requiredProfileObject(data, names)
	if err != nil {
		return ResourceAllocation{}, err
	}
	a := ResourceAllocation{}
	limits := []*ServiceLimit{&a.WordPress, &a.Database, &a.Setup, &a.SSH, &a.DevTools, &a.Editor, &a.TestDB}
	for i, limit := range limits {
		fields, err := requiredProfileObject(fields[names[i]], []string{"cpu_millis", "memory_mb"})
		if err != nil {
			return a, fmt.Errorf("%s: %w", names[i], err)
		}
		limit.CPUMillis, err = profileInteger(fields["cpu_millis"])
		if err != nil {
			return a, fmt.Errorf("%s.cpu_millis: %w", names[i], err)
		}
		limit.MemoryMB, err = profileInteger(fields["memory_mb"])
		if err != nil {
			return a, fmt.Errorf("%s.memory_mb: %w", names[i], err)
		}
	}
	a.DiskMB, err = profileInteger(fields["disk_mb"])
	if err != nil || a.DiskMB != 0 {
		return a, errors.New("disk_mb must be zero")
	}
	if _, err := a.total(environment); err != nil {
		return a, err
	}
	return a, nil
}

func loadSizeProfiles(path string) (SizeProfiles, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			err = pathErr.Err
		}
		return nil, fmt.Errorf("AERIS_SIZE_PROFILES_FILE: cannot read file: %w", err)
	}
	names := []string{"lightweight", "standard", "expanded"}
	fields, err := profileObject(data, names)
	if err != nil {
		return nil, fmt.Errorf("AERIS_SIZE_PROFILES_FILE: %w", err)
	}
	if len(fields) == 0 {
		return nil, errors.New("AERIS_SIZE_PROFILES_FILE: at least one size profile is required")
	}
	environments := []string{"development", "staging", "production"}
	profiles := make(SizeProfiles, len(fields))
	var previous ResourcePlan
	var previousName string
	for _, name := range names {
		raw, ok := fields[name]
		if !ok {
			continue
		}
		entries, err := requiredProfileObject(raw, environments)
		if err != nil {
			return nil, fmt.Errorf("AERIS_SIZE_PROFILES_FILE: %s: %w", name, err)
		}
		plan := make(ResourcePlan, len(environments))
		for _, environment := range environments {
			allocation, err := parseProfileAllocation(entries[environment], environment)
			if err != nil {
				return nil, fmt.Errorf("AERIS_SIZE_PROFILES_FILE: %s.%s: %w", name, environment, err)
			}
			if previous != nil && allocationWithin(previous[environment], allocation, environment) != nil {
				return nil, fmt.Errorf("AERIS_SIZE_PROFILES_FILE: %s.%s must not be smaller than %s for any service CPU or memory", name, environment, previousName)
			}
			plan[environment] = allocation
		}
		profiles[name] = plan
		previous, previousName = plan, name
	}
	return profiles, nil
}

func cloneSizeProfiles(profiles SizeProfiles) SizeProfiles {
	if profiles == nil {
		return nil
	}
	copy := make(SizeProfiles, len(profiles))
	for name, plan := range profiles {
		copy[name] = make(ResourcePlan, len(plan))
		for environment, allocation := range plan {
			copy[name][environment] = allocation
		}
	}
	return copy
}
