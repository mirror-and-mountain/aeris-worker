package sites

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// EnvironmentUsage is a snapshot of running containers in one owned project.
type EnvironmentUsage struct {
	Slug             string  `json:"slug"`
	Environment      string  `json:"environment"`
	Containers       int     `json:"containers"`
	CPUPercent       float64 `json:"cpu_percent"`
	MemoryBytes      float64 `json:"memory_bytes"`
	MemoryLimitBytes float64 `json:"memory_limit_bytes"`
}

func (m *Manager) UsageSupported() bool {
	return m.engine == "docker"
}

func (m *Manager) InspectUsage(ctx context.Context) ([]EnvironmentUsage, error) {
	if !m.UsageSupported() {
		return nil, errors.New("usage inspection requires Docker")
	}
	return inspectUsage(ctx, m.root, m.engine, os.Environ(), m.runner)
}

// InspectUsage reads worker metadata and Docker state without taking the worker
// lock or invoking lifecycle operations. env must match the worker's Docker environment.
func InspectUsage(ctx context.Context, root, engine string, env []string) ([]EnvironmentUsage, error) {
	return inspectUsage(ctx, root, engine, env, commandRunner{})
}

func inspectUsage(ctx context.Context, root, engine string, env []string, runner Runner) ([]EnvironmentUsage, error) {
	if root == "" || engine == "" {
		return nil, errors.New("worker data directory and Docker executable are required")
	}
	info, err := os.Lstat(root)
	if err != nil {
		return nil, fmt.Errorf("inspect worker data directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("worker data directory must be a private real directory")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("list worker data directory: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	run := func(args ...string) ([]byte, error) {
		var output bytes.Buffer
		var err error
		if split, ok := runner.(splitRunner); ok {
			err = split.RunSplit(ctx, engine, args, env, &output, io.Discard)
		} else {
			err = runner.Run(ctx, engine, args, env, &output)
		}
		return output.Bytes(), err
	}
	// Check the configured daemon even when there are no recorded sites.
	if _, err := run("info", "--format", "{{.ID}}"); err != nil {
		return nil, fmt.Errorf("Docker is unavailable: %w", err)
	}
	type project struct{ slug, environment, name string }
	var projects []project
	seenProjects := make(map[string]bool)
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".") && entry.Type()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("site directory %s must not be a symlink", entry.Name())
		}
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if !slugPattern.MatchString(entry.Name()) {
			return nil, fmt.Errorf("invalid site directory %q", entry.Name())
		}
		path := filepath.Join(root, entry.Name(), "site.json")
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("site %s metadata must be a regular file", entry.Name())
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read site %s metadata: %w", entry.Name(), err)
		}
		var rec struct {
			Slug        string `json:"slug"`
			Environment string `json:"environment"`
			Project     string `json:"project"`
		}
		if err := json.Unmarshal(data, &rec); err != nil {
			return nil, fmt.Errorf("decode site %s metadata: %w", entry.Name(), err)
		}
		if rec.Slug != entry.Name() || !ownedProjectName(rec.Project, rec.Slug) || seenProjects[rec.Project] {
			return nil, fmt.Errorf("site %s has invalid or duplicate ownership metadata", entry.Name())
		}
		seenProjects[rec.Project] = true
		if rec.Environment == "" {
			rec.Environment = "development"
		}
		if rec.Environment != "development" && rec.Environment != "staging" && rec.Environment != "production" {
			return nil, fmt.Errorf("site %s has invalid environment metadata", entry.Name())
		}
		projects = append(projects, project{rec.Slug, rec.Environment, rec.Project})
	}

	var result []EnvironmentUsage
	containerProject := make(map[string]int)
	var ids []string
	for _, p := range projects {
		output, err := run("ps", "--no-trunc", "--filter", "label=com.docker.compose.project="+p.name, "--format", "{{.ID}}")
		if err != nil {
			return nil, fmt.Errorf("list Docker containers for site %s: %w", p.slug, err)
		}
		lines := strings.Fields(string(output))
		if len(lines) == 0 {
			continue
		}
		index := len(result)
		result = append(result, EnvironmentUsage{Slug: p.slug, Environment: p.environment, Containers: len(lines)})
		for _, id := range lines {
			if !containerIDPattern.MatchString(id) {
				return nil, fmt.Errorf("invalid Docker container ID for site %s", p.slug)
			}
			if _, exists := containerProject[id]; exists {
				return nil, errors.New("Docker returned a duplicate container")
			}
			containerProject[id] = index
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return result, nil
	}
	args := append([]string{"stats", "--no-stream", "--no-trunc", "--format", "{{json .}}"}, ids...)
	output, err := run(args...)
	if err != nil {
		return nil, fmt.Errorf("Docker container metrics are unavailable: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(output))
	seen := make(map[string]bool)
	for {
		var row struct {
			ID     string `json:"ID"`
			CPU    string `json:"CPUPerc"`
			Memory string `json:"MemUsage"`
		}
		if err := decoder.Decode(&row); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("decode Docker metrics: %w", err)
		}
		index, ok := containerProject[row.ID]
		if !ok || seen[row.ID] {
			return nil, errors.New("Docker returned unexpected or duplicate container metrics")
		}
		cpu, err := parseCPUPercent(row.CPU)
		if err != nil {
			return nil, fmt.Errorf("Docker CPU metrics unavailable for site %s", result[index].Slug)
		}
		used, limit, err := parseMemoryUsage(row.Memory)
		if err != nil {
			return nil, fmt.Errorf("Docker memory metrics unavailable for site %s", result[index].Slug)
		}
		seen[row.ID] = true
		result[index].CPUPercent += cpu
		result[index].MemoryBytes += used
		result[index].MemoryLimitBytes += limit
	}
	if len(seen) != len(ids) {
		return nil, errors.New("Docker did not return metrics for every running container; retry")
	}
	return result, nil
}

var containerIDPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var memoryPattern = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)\s*(B|kB|KB|MB|GB|TB|KiB|MiB|GiB|TiB)$`)

func parseCPUPercent(value string) (float64, error) {
	if !strings.HasSuffix(value, "%") {
		return 0, errors.New("missing CPU percentage")
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(value, "%")), 64)
	if err != nil || n < 0 || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, errors.New("invalid CPU percentage")
	}
	return n, nil
}

func parseMemoryUsage(value string) (float64, float64, error) {
	parts := strings.Split(value, "/")
	if len(parts) != 2 {
		return 0, 0, errors.New("invalid memory usage")
	}
	parse := func(s string) (float64, error) {
		m := memoryPattern.FindStringSubmatch(strings.TrimSpace(s))
		if m == nil {
			return 0, errors.New("invalid memory quantity")
		}
		n, err := strconv.ParseFloat(m[1], 64)
		if err != nil || math.IsInf(n, 0) {
			return 0, errors.New("invalid memory quantity")
		}
		units := map[string]float64{"B": 1, "kB": 1e3, "KB": 1e3, "MB": 1e6, "GB": 1e9, "TB": 1e12, "KiB": 1 << 10, "MiB": 1 << 20, "GiB": 1 << 30, "TiB": 1 << 40}
		return n * units[m[2]], nil
	}
	used, err := parse(parts[0])
	if err != nil {
		return 0, 0, err
	}
	limit, err := parse(parts[1])
	return used, limit, err
}
