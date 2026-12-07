package sites

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type inspectRunner struct {
	run func([]string) (string, error)
}

func (r inspectRunner) Run(_ context.Context, _ string, args, _ []string, out io.Writer) error {
	output, err := r.run(args)
	fmt.Fprint(out, output)
	return err
}

func inspectRecord(t *testing.T, root, slug, environment, project string) {
	t.Helper()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, slug)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	data := fmt.Sprintf(`{"slug":%q,"environment":%q,"project":%q}`, slug, environment, project)
	if err := os.WriteFile(filepath.Join(dir, "site.json"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestInspectUsageGroupsOnlyOwnedRunningProjects(t *testing.T) {
	root := t.TempDir()
	inspectRecord(t, root, "alpha", "", "aeris-alpha-012345abcdef")
	inspectRecord(t, root, "alpha-prod", "production", "aeris-alpha-prod-123456abcdef")
	inspectRecord(t, root, "stopped", "staging", "aeris-stopped-123456abcdef")
	a, b, c := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	runner := inspectRunner{func(args []string) (string, error) {
		switch args[0] {
		case "info":
			return "daemon\n", nil
		case "ps":
			switch args[3] {
			case "label=com.docker.compose.project=aeris-alpha-012345abcdef":
				return a + "\n" + b + "\n", nil
			case "label=com.docker.compose.project=aeris-alpha-prod-123456abcdef":
				return c + "\n", nil
			case "label=com.docker.compose.project=aeris-stopped-123456abcdef":
				return "", nil
			}
		case "stats":
			if strings.Join(args[5:], ",") != strings.Join([]string{a, b, c}, ",") {
				t.Fatalf("unexpected container scope: %v", args)
			}
			return fmt.Sprintf(`{"ID":%q,"CPUPerc":"12.50%%","MemUsage":"1 MiB / 2 GiB"}
{"ID":%q,"CPUPerc":"110.00%%","MemUsage":"2 MiB / 512 MiB"}
{"ID":%q,"CPUPerc":"0.50%%","MemUsage":"1 MB / 2 MB"}`, a, b, c), nil
		}
		t.Fatalf("unexpected Docker command: %v", args)
		return "", nil
	}}
	rows, err := inspectUsage(context.Background(), root, "docker", nil, runner)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Slug != "alpha" || rows[0].Environment != "development" ||
		rows[0].Containers != 2 || rows[0].CPUPercent != 122.5 ||
		rows[0].MemoryBytes != 3*(1<<20) || rows[0].MemoryLimitBytes != 2560*(1<<20) ||
		rows[1].Slug != "alpha-prod" || rows[1].Containers != 1 || rows[1].MemoryBytes != 1e6 {
		t.Fatalf("unexpected usage: %+v", rows)
	}
}

func TestInspectUsageErrorsAndEmpty(t *testing.T) {
	id := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, ps, stats, want string
		infoErr, statsErr     bool
	}{
		{name: "daemon unavailable", infoErr: true, want: "Docker is unavailable"},
		{name: "no running containers"},
		{name: "missing metrics", ps: id, want: "did not return metrics"},
		{name: "stats unavailable", ps: id, statsErr: true, want: "Docker container metrics are unavailable"},
		{name: "invalid cpu", ps: id, stats: fmt.Sprintf(`{"ID":%q,"CPUPerc":"--","MemUsage":"1 MiB / 2 MiB"}`, id), want: "CPU metrics unavailable"},
		{name: "invalid memory", ps: id, stats: fmt.Sprintf(`{"ID":%q,"CPUPerc":"1%%","MemUsage":"-- / --"}`, id), want: "memory metrics unavailable"},
		{name: "unrelated metrics", ps: id, stats: fmt.Sprintf(`{"ID":%q,"CPUPerc":"1%%","MemUsage":"1 MiB / 2 MiB"}`, strings.Repeat("b", 64)), want: "unexpected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			inspectRecord(t, root, "site", "staging", "aeris-site-012345abcdef")
			runner := inspectRunner{func(args []string) (string, error) {
				switch args[0] {
				case "info":
					if tc.infoErr {
						return "", errors.New("unavailable")
					}
				case "ps":
					return tc.ps, nil
				case "stats":
					if tc.statsErr {
						return "", errors.New("unavailable")
					}
					return tc.stats, nil
				}
				return "", nil
			}}
			rows, err := inspectUsage(context.Background(), root, "docker", nil, runner)
			if tc.want == "" {
				if err != nil || len(rows) != 0 {
					t.Fatalf("got %+v, %v", rows, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %+v, %v; want %s", rows, err, tc.want)
			}
		})
	}
}

func TestInspectUsageRejectsInvalidOwnership(t *testing.T) {
	root := t.TempDir()
	inspectRecord(t, root, "site", "", "aeris-someone-012345abcdef")
	_, err := inspectUsage(context.Background(), root, "docker", nil, inspectRunner{func([]string) (string, error) { return "", nil }})
	if err == nil || !strings.Contains(err.Error(), "ownership") {
		t.Fatalf("expected ownership error, got %v", err)
	}
}
