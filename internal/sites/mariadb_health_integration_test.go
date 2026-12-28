package sites

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDockerMariaDBSlowStartup(t *testing.T) {
	if os.Getenv("AERIS_TEST_MARIADB_HEALTH") != "1" {
		t.Skip("set AERIS_TEST_MARIADB_HEALTH=1 for disposable Docker health checks")
	}

	image := os.Getenv("AERIS_TEST_MARIADB_IMAGE")
	if image == "" {
		image = "mariadb:10.11"
	}
	templates, err := filepath.Abs("../../deploy/shared")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("docker", "compose", "-f", filepath.Join(templates, "compose.yaml"),
		"-f", filepath.Join(templates, "compose.dev.yaml"), "--profile", "development", "config", "--format", "json")
	cmd.Env = append(os.Environ(),
		"AERIS_APP_CPUS=1", "AERIS_APP_MEMORY=512m",
		"AERIS_DATABASE_CPUS=0.1", "AERIS_DATABASE_MEMORY=256m",
		"AERIS_TEST_DB_CPUS=0.1", "AERIS_TEST_DB_MEMORY=256m",
		"MARIADB_ROOT_PASSWORD=fixture", "MARIADB_PASSWORD=fixture",
		"MARIADB_DATABASE=fixture", "MARIADB_USER=fixture",
		"AERIS_APP_IMAGE=aeris-health-test", "AERIS_DATABASE_IMAGE="+image,
		"SITE_FILES_PATH="+t.TempDir(), "AERIS_NETWORK_NAME=aeris-health-test",
		"AERIS_NETWORK_BRIDGE=br-health-test")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("render Compose configuration: %v: %s", err, output)
	}
	var config struct {
		Services map[string]struct {
			Healthcheck struct {
				Test        []string `json:"test"`
				Interval    string   `json:"interval"`
				Timeout     string   `json:"timeout"`
				Retries     int      `json:"retries"`
				StartPeriod string   `json:"start_period"`
			} `json:"healthcheck"`
		} `json:"services"`
	}
	if err := json.Unmarshal(output, &config); err != nil {
		t.Fatal(err)
	}

	for _, service := range []string{databaseService, testDatabaseService} {
		t.Run(service, func(t *testing.T) {
			t.Parallel()
			health := config.Services[service].Healthcheck
			if len(health.Test) < 2 || health.Test[0] != "CMD" || health.Interval == "" || health.Timeout == "" || health.Retries < 1 {
				t.Fatalf("missing database health check: %+v", health)
			}
			startPeriod := health.StartPeriod
			if startPeriod == "" {
				startPeriod = "0s"
			}
			args := []string{"run", "-d", "--network", "none", "--pull", "never",
				"--cpus", "0.1", "--memory", "512m",
				"--env", "MARIADB_ALLOW_EMPTY_ROOT_PASSWORD=1",
				"--health-cmd", strings.Join(health.Test[1:], " "),
				"--health-interval", health.Interval, "--health-timeout", health.Timeout,
				"--health-retries", fmt.Sprint(health.Retries), "--health-start-period", startPeriod,
				"--entrypoint", "/bin/sh"}
			if runtime := os.Getenv("AERIS_TEST_MARIADB_RUNTIME"); runtime != "" {
				args = append(args, "--runtime", runtime)
			}
			args = append(args, image, "-c", "sleep 80; exec docker-entrypoint.sh mariadbd")
			output, err := exec.Command("docker", args...).CombinedOutput()
			if err != nil {
				t.Fatalf("start disposable database: %v: %s", err, output)
			}
			id := strings.TrimSpace(string(output))
			t.Cleanup(func() {
				if output, err := exec.Command("docker", "rm", "-f", "-v", id).CombinedOutput(); err != nil {
					t.Errorf("remove disposable database: %v: %s", err, output)
				}
			})

			inspect := func() (string, int, bool) {
				t.Helper()
				output, err := exec.Command("docker", "inspect", "--format", "{{json .State.Health}}", id).CombinedOutput()
				if err != nil {
					t.Fatalf("inspect database health: %v: %s", err, output)
				}
				var state struct {
					Status string `json:"Status"`
					Log    []struct {
						ExitCode int `json:"ExitCode"`
					} `json:"Log"`
				}
				if err := json.Unmarshal(output, &state); err != nil {
					t.Fatal(err)
				}
				failed := len(state.Log) > 0
				for _, check := range state.Log {
					failed = failed && check.ExitCode != 0
				}
				return state.Status, len(state.Log), failed
			}

			time.Sleep(65 * time.Second)
			status, checks, failed := inspect()
			if status != "starting" || !failed {
				t.Fatalf("database with delayed startup: health=%s, checks=%d, failed=%t; want starting after failing checks", status, checks, failed)
			}
			deadline := time.Now().Add(4 * time.Minute)
			for time.Now().Before(deadline) {
				time.Sleep(5 * time.Second)
				status, _, _ := inspect()
				if status == "healthy" {
					return
				}
				if status != "starting" {
					healthOutput, _ := exec.Command("docker", "inspect", "--format", "{{json .State}}", id).CombinedOutput()
					logOutput, _ := exec.Command("docker", "logs", "--tail", "40", id).CombinedOutput()
					t.Fatalf("database became %s before it was ready: health=%s\nlogs=%s", status, healthOutput, logOutput)
				}
			}
			t.Fatal("database did not become healthy after delayed startup")
		})
	}
}
