package sites

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDockerProvisionPreparesFileOwnership(t *testing.T) {
	if os.Getenv("AERIS_DOCKER_PROVISION_SMOKE") != "1" {
		t.Skip("set AERIS_DOCKER_PROVISION_SMOKE=1 to test disposable Docker provisioning")
	}
	t.Setenv("AERIS_SITE_UID", "33")
	t.Setenv("AERIS_SITE_GID", "33")
	t.Setenv("AERIS_HOST_CPU_MILLIS", "")
	t.Setenv("AERIS_HOST_MEMORY_MB", "")
	t.Setenv("AERIS_HOST_MAX_SITES", "")
	t.Setenv("AERIS_XFS_QUOTAS", "")
	m := newTestManager(t, commandRunner{})
	m.engine = "docker"
	compose := `services:
  wordpress:
    image: aeris-site-setup:33-33
    entrypoint: ["sh", "-c", "sleep 300"]
    volumes:
      - ${SITE_FILES_PATH}:/var/www/html
`
	setup := `services:
  setup:
    image: aeris-site-setup:33-33
    profiles: ["setup"]
    entrypoint: ["sh", "-c", "mkdir /var/www/html/.meros-setup-lock && rmdir /var/www/html/.meros-setup-lock"]
    volumes:
      - ${SITE_FILES_PATH}:/var/www/html
`
	for name, content := range map[string]string{
		"compose.yaml": compose, "compose.setup.yaml": setup, "compose.dev.yaml": "services: {}\n",
	} {
		if err := os.WriteFile(filepath.Join(m.templates, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	req := validRequest(t)
	t.Cleanup(func() {
		m.jobs.Wait()
		if rec, err := m.readRecord(req.Slug); err == nil {
			if err := m.runLifecycle(rec, []string{"down", "--volumes", "--remove-orphans"}); err != nil {
				t.Errorf("clean up disposable Compose project: %v", err)
			}
		}
	})
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	site, err := m.readRecord(req.Slug)
	if err != nil || site.Status != "ready" {
		log, _ := os.ReadFile(filepath.Join(m.root, req.Slug, "provision.log"))
		t.Fatalf("provisioned site status = %q, %v; log: %s", site.Status, err, log)
	}
}

func TestRealComposeLifecycle(t *testing.T) {
	if os.Getenv("AERIS_TEST_REAL_COMPOSE") != "1" {
		t.Skip("set AERIS_TEST_REAL_COMPOSE=1 to test with a local Podman Compose provider")
	}
	dir := t.TempDir()
	templates := filepath.Join(dir, "templates")
	root := filepath.Join(dir, "state")
	if err := os.Mkdir(templates, 0700); err != nil {
		t.Fatal(err)
	}
	compose := `services:
  app:
    image: docker.io/library/golang:1.22
    command: ["sh", "-c", "echo retained > /data/marker; sleep 600"]
    volumes:
      - data:/data
volumes:
  data:
`
	for name, content := range map[string]string{
		"compose.yaml": compose, "compose.dev.yaml": "services: {}\n",
		"compose.setup.yaml": "services: {}\n", "Dockerfile": "", "setup.sh": "", "deny-git.conf": "",
	} {
		if err := os.WriteFile(filepath.Join(templates, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	m, err := NewManager(context.Background(), root, templates, "podman")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	}()
	suffix, err := randomHex(6)
	if err != nil {
		t.Fatal(err)
	}
	rec := record{Site: Site{Slug: "lifecycle-test", Title: "Test", Port: 8082, Status: "removed"}, Project: "aeris-lifecycle-test-" + suffix}
	if err := os.Mkdir(filepath.Join(root, rec.Slug), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, rec.Slug, "files"), 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, rec.Slug, "files", "marker")
	if err := os.WriteFile(file, []byte("retained"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := os.Stat(filepath.Join(root, rec.Slug)); err == nil {
			cmd := exec.Command("podman", "compose", "-p", rec.Project, "-f", filepath.Join(templates, "compose.yaml"), "-f", filepath.Join(templates, "compose.dev.yaml"), "down", "--volumes", "--remove-orphans")
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("clean up disposable Compose project: %v: %s", err, output)
			}
		}
	})
	m.checkReady = func(context.Context, record) error { return nil }
	for _, action := range []string{"start", "stop", "remove"} {
		if _, err := m.Operate(rec.Slug, action); err != nil {
			t.Fatalf("%s: %v (see %s)", action, err, filepath.Join(root, rec.Slug, "lifecycle.log"))
		}
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("ordinary removal deleted files: %v", err)
	}
	volume := rec.Project + "_data"
	cmd := exec.Command("podman", "run", "--rm", "-v", volume+":/data:ro", "docker.io/library/golang:1.22", "cat", "/data/marker")
	output, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(output)) != "retained" {
		t.Fatalf("database volume not retained: %v: %s", err, output)
	}
	if err := m.Purge(rec.Slug, rec.Slug); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("podman", "volume", "exists", volume).Run(); err == nil {
		t.Fatal("purge left the named volume")
	}
	if _, err := os.Stat(filepath.Join(root, rec.Slug)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("purge left the site directory: %v", err)
	}
}
