package sites

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

type environmentLimitRecord struct {
	Limit *int64 `json:"limit"`
}

func validateEnvironmentLimit(limit *int64) error {
	if limit != nil && (*limit < 1 || *limit > 100000) {
		return fmt.Errorf("%w: environment limit must be between 1 and 100000, or null", ErrInvalid)
	}
	return nil
}

func readEnvironmentLimit(root string) (*int64, error) {
	path := filepath.Join(root, ".environment-limit.json")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 4096 {
		return nil, errors.New("invalid environment limit record")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || len(fields) != 1 || fields["limit"] == nil {
		return nil, errors.New("invalid environment limit record")
	}
	var record environmentLimitRecord
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return nil, fmt.Errorf("decode environment limit: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, errors.New("invalid trailing environment limit data")
	}
	if err := validateEnvironmentLimit(record.Limit); err != nil {
		return nil, err
	}
	return record.Limit, nil
}

// SetEnvironmentLimit atomically changes the worker-wide admission ceiling.
// Existing environments are retained when a limit is reduced.
func (m *Manager) SetEnvironmentLimit(limit *int64) error {
	if err := validateEnvironmentLimit(limit); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	data, err := json.Marshal(environmentLimitRecord{Limit: limit})
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(m.root, ".environment-limit-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), filepath.Join(m.root, ".environment-limit.json")); err != nil {
		return err
	}
	m.environmentLimit = nil
	if limit != nil {
		value := *limit
		m.environmentLimit = &value
	}
	dir, err := os.Open(m.root)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
