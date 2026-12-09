package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

func testData(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), ".devcontainer", "local", "data")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestResetChecksLockAndCloudflareBeforeChangingData(t *testing.T) {
	root := testData(t)
	marker := filepath.Join(root, "fixture")
	if err := os.WriteFile(marker, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	lock, err := sites.AcquireWorkerDataLock(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := reset(root, ".", true, true); err == nil {
		t.Fatal("accepted a running worker")
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".cloudflare-connector.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := reset(root, ".", true, false); err == nil {
		t.Fatal("accepted a managed Cloudflare connector")
	}
	token := filepath.Join(root, ".cloudflare-token")
	if err := os.WriteFile(token, []byte("private fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := reset(root, ".", true, true); err != nil {
		t.Fatalf("forced preflight rejected retained connector state: %v", err)
	}
	for _, path := range []string{token, filepath.Join(root, ".cloudflare-connector.json")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("preflight removed connector state: %v", err)
		}
	}
	siteDir := filepath.Join(root, "example")
	if err := os.Mkdir(siteDir, 0700); err != nil {
		t.Fatal(err)
	}
	site := `{"slug":"example","project":"aeris-example-123456abcdef","status":"ready","managed_ingress":true}`
	if err := os.WriteFile(filepath.Join(siteDir, "site.json"), []byte(site), 0600); err != nil {
		t.Fatal(err)
	}
	if err := reset(root, ".", true, true); err == nil || !strings.Contains(err.Error(), "managed ingress") {
		t.Fatalf("accepted managed ingress: %v", err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "keep" {
		t.Fatalf("preflight changed worker data: %q %v", data, err)
	}
}

func TestResetPurgesChildrenBeforeRootAndClearsWorkerState(t *testing.T) {
	root := testData(t)
	templates, err := filepath.Abs("../../deploy/wordpress")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	log := filepath.Join(t.TempDir(), "docker.log")
	docker := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$TEST_DOCKER_LOG\"\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(docker), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEST_DOCKER_LOG", log)
	t.Setenv("AERIS_HOST_CPU_MILLIS", "5000")
	t.Setenv("AERIS_HOST_MEMORY_MB", "5632")
	for _, spec := range []struct{ slug, source, environment string }{
		{"example", "", "development"},
		{"example-prod", "example", "production"},
	} {
		dir := filepath.Join(root, spec.slug)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		record := map[string]any{
			"slug": spec.slug, "source_site_slug": spec.source, "environment": spec.environment,
			"status": "ready", "project": "aeris-" + spec.slug + "-123456abcdef",
			"resources": sites.DefaultAllocation(spec.environment),
		}
		data, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "site.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, ".fixture"), []byte("old state"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".cloudflare-connector.json", ".cloudflare-token"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := reset(root, templates, false, true); err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	var teardowns []string
	for _, line := range strings.Split(string(calls), "\n") {
		if strings.Contains(line, "down --volumes --remove-orphans") {
			teardowns = append(teardowns, line)
		}
	}
	if len(teardowns) != 2 || !strings.Contains(teardowns[0], "-p aeris-example-prod-123456abcdef") ||
		!strings.Contains(teardowns[1], "-p aeris-example-123456abcdef") {
		t.Fatalf("unexpected teardown order: %s", calls)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != ".worker.lock" {
		t.Fatalf("worker state was not cleared safely: %v %v", entries, err)
	}
}

func TestResetRejectsUnrelatedOrSymlinkedPaths(t *testing.T) {
	if err := reset(t.TempDir(), ".", true, true); err == nil {
		t.Fatal("accepted an unrelated directory")
	}

	parent := filepath.Join(t.TempDir(), ".devcontainer", "local")
	if err := os.MkdirAll(parent, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(parent, "data")); err != nil {
		t.Fatal(err)
	}
	if err := reset(filepath.Join(parent, "data"), ".", true, true); err == nil {
		t.Fatal("accepted a symlinked data directory")
	}
}

func TestResetRejectsUnownedSiteProject(t *testing.T) {
	root := testData(t)
	dir := filepath.Join(root, "example")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "site.json"),
		[]byte(`{"slug":"example","project":"other-project","status":"ready"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := reset(root, ".", true, true); err == nil || !strings.Contains(err.Error(), "invalid project") {
		t.Fatalf("accepted unrelated Docker project: %v", err)
	}
}
