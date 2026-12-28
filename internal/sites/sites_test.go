package sites

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/apps"
	"github.com/mirror-and-mountain/aeris-worker/internal/runtimerelease"
	"github.com/mirror-and-mountain/aeris-worker/internal/stack"
)

type fakeRunner struct {
	mu     sync.Mutex
	envs   [][]string
	args   [][]string
	err    error
	states map[string]string
}

func (r *fakeRunner) Run(_ context.Context, _ string, args []string, env []string, output io.Writer) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if contains(args, "ps") && contains(args, "--format") {
		project := ""
		for i, arg := range args {
			if arg == "-p" && i+1 < len(args) {
				project = args[i+1]
				break
			}
		}
		state := r.states[project]
		data := healthyRuntimeJSON
		if state == "stopped" {
			data = `[{"Service":"app","State":"exited"},{"Service":"database","State":"exited"}]`
		}
		if state == "removed" {
			data = `[]`
		}
		_, err := io.WriteString(output, data)
		return errors.Join(r.err, err)
	}
	r.envs = append(r.envs, env)
	r.args = append(r.args, append([]string(nil), args...))
	if r.err == nil && contains(args, "compose") {
		project := ""
		for i, arg := range args {
			if arg == "-p" && i+1 < len(args) {
				project = args[i+1]
				break
			}
		}
		if r.states == nil {
			r.states = map[string]string{}
		}
		if contains(args, "stop") {
			r.states[project] = "stopped"
		}
		if contains(args, "down") {
			r.states[project] = "removed"
		}
		if contains(args, "up") {
			r.states[project] = "ready"
		}
	}
	return r.err
}

func newTestManager(t *testing.T, runner Runner) *Manager {
	t.Helper()
	root := filepath.Join(t.TempDir(), "state")
	m, err := newManager(context.Background(), root, testTemplates(t), "podman", runner)
	if err != nil {
		t.Fatal(err)
	}
	m.hostBudget = ServiceLimit{CPUMillis: 1000000, MemoryMB: 1000000}
	m.checkReady = func(context.Context, record) error { return nil }
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
	})
	return m
}

// testTemplates returns the repository's environment template source.
func testTemplates(t *testing.T) string {
	t.Helper()
	templates, err := filepath.Abs(filepath.Join("..", "..", "deploy"))
	if err != nil {
		t.Fatal(err)
	}
	return templates
}

// overrideTemplates replaces assembled Meros templates and drops the app's
// Compose overlays so tests run exactly the given Compose definitions.
func overrideTemplates(t *testing.T, m *Manager, files map[string]string) {
	t.Helper()
	dir := stack.Dir(m.root, "meros")
	overlays, err := filepath.Glob(filepath.Join(dir, "compose*.meros.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, overlay := range overlays {
		if err := os.Remove(overlay); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func validRequest(t *testing.T) Request {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	allocation := DefaultAllocation("development")
	return Request{Application: "meros", Slug: "example-site", Title: "Example", Port: port, AdminUser: "admin", AdminEmail: "admin@example.test", AdminPassword: "temporary-secret", Resources: &allocation}
}

func TestUpdateBusyReportsMutationsAndSynchronization(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	if busy, err := m.UpdateBusy(); err != nil || busy {
		t.Fatalf("empty manager busy = %t, %v", busy, err)
	}
	if err := os.MkdirAll(filepath.Join(m.root, "example-site"), 0700); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	err := m.writeRecord(record{
		Site:    Site{Application: "meros", Slug: "example-site", Status: "provisioning"},
		Project: "aeris-example-site-012345abcdef",
	})
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if busy, err := m.UpdateBusy(); err != nil || !busy {
		t.Fatalf("provisioning manager busy = %t, %v", busy, err)
	}
	m.mu.Lock()
	delete(m.syncRuns, "example-site")
	if err := os.RemoveAll(filepath.Join(m.root, "example-site")); err != nil {
		m.mu.Unlock()
		t.Fatal(err)
	}
	m.syncRuns["example-site"] = &portalSyncRun{}
	m.mu.Unlock()
	if busy, err := m.UpdateBusy(); err != nil || !busy {
		t.Fatalf("sync manager busy = %t, %v", busy, err)
	}
}

func TestCreateProvisionAndProtectCredentials(t *testing.T) {
	runner := &fakeRunner{}
	m := newTestManager(t, runner)
	req := validRequest(t)
	created, err := m.Create(req)
	if err != nil || created.Status != "provisioning" {
		t.Fatalf("Create = %#v, %v", created, err)
	}
	m.jobs.Wait()
	site, err := m.Get(req.Slug)
	if err != nil || site.Status != "ready" {
		t.Fatalf("Get = %#v, %v", site, err)
	}
	data, err := os.ReadFile(filepath.Join(m.root, req.Slug, "site.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), req.AdminPassword) {
		t.Fatal("administrator password was persisted")
	}
	info, err := os.Stat(filepath.Join(m.root, req.Slug, "site.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("site metadata permissions = %v, %v", info, err)
	}
	if len(runner.envs) != 3 || contains(runner.envs[0], "SITE_ADMIN_PASSWORD="+req.AdminPassword) ||
		!contains(runner.envs[1], "SITE_ADMIN_PASSWORD="+req.AdminPassword) || contains(runner.envs[2], "SITE_ADMIN_PASSWORD="+req.AdminPassword) {
		t.Fatalf("administrator password was not confined to setup environment")
	}
	if !contains(runner.args[0], "chown") || !contains(runner.args[0], m.siteUID+":"+m.siteGID) ||
		!contains(runner.args[0], "CHOWN") || !contains(runner.args[0], "DAC_OVERRIDE") ||
		!contains(runner.args[1], "setup") {
		t.Fatalf("site ownership was not prepared before setup: %v", runner.args)
	}
	if _, err := m.Create(req); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate Create error = %v", err)
	}
}

func TestProvisionStopsWhenFileOwnershipPreparationFails(t *testing.T) {
	runner := &fakeRunner{err: errors.New("ownership command failed")}
	m := newTestManager(t, runner)
	req := validRequest(t)
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	site, err := m.Get(req.Slug)
	if err != nil || site.Status != "failed" {
		t.Fatalf("site = %#v, %v", site, err)
	}
	if len(runner.args) != 1 || !contains(runner.args[0], "chown") {
		t.Fatalf("setup ran after ownership preparation failed: %v", runner.args)
	}
	log, err := os.ReadFile(filepath.Join(m.root, req.Slug, "provision.log"))
	if err != nil || !strings.Contains(string(log), "Failed to prepare site file ownership") {
		t.Fatalf("ownership failure not recorded: %s, %v", log, err)
	}
}

func TestPublicSiteURLIsPersistedForSetup(t *testing.T) {
	runner := &fakeRunner{}
	m := newTestManager(t, runner)
	req := validRequest(t)
	req.PublicURL = "https://site.example.test"
	created, err := m.Create(req)
	if err != nil || created.URL != req.PublicURL {
		t.Fatalf("Create = %#v, %v", created, err)
	}
	m.jobs.Wait()
	stored, err := m.Get(req.Slug)
	if err != nil || stored.URL != req.PublicURL {
		t.Fatalf("persisted site = %#v, %v", stored, err)
	}
	if len(runner.envs) != 3 || !contains(runner.envs[1], "SITE_URL="+req.PublicURL) {
		t.Fatal("public URL not passed to setup")
	}
}

func TestPublicSiteURLValidation(t *testing.T) {
	for _, invalid := range []string{
		"http://site.example.test", "https://localhost", "https://127.0.0.1",
		"https://Site.example.test", "https://site.example.test/", "https://site.example.test:443",
		"https://user@site.example.test", "https://site.example.test?query=1",
		"https://site.example.test#fragment", "https://a..example.test",
		"https://" + strings.Repeat("a", 64) + ".example.test",
	} {
		if validPublicURL(invalid) {
			t.Fatalf("invalid public URL accepted: %q", invalid)
		}
	}
	for _, valid := range []string{"https://site.example.test", "https://xn--example-9d0b.example"} {
		if !validPublicURL(valid) {
			t.Fatalf("valid public URL rejected: %q", valid)
		}
	}
}

func TestAutomaticPortsAreDistinctAndReservedForStoppedSites(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	req := validRequest(t)
	req.Port = 0
	req.AutoPort = true
	var wg sync.WaitGroup
	results := make(chan Site, 8)
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			current := req
			current.Slug = fmt.Sprintf("site-%d", i)
			site, err := m.Create(current)
			if err != nil {
				errs <- err
				return
			}
			results <- site
		}(i)
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	ports := map[int]bool{}
	for site := range results {
		if site.Port < 1024 || ports[site.Port] || site.URL != fmt.Sprintf("http://localhost:%d", site.Port) {
			t.Fatalf("invalid or duplicate allocation: %#v", site)
		}
		ports[site.Port] = true
	}
	if len(ports) != 8 {
		t.Fatalf("allocated %d ports, want 8", len(ports))
	}
	m.jobs.Wait()
	stopped, err := m.Operate("site-0", "stop")
	if err != nil {
		t.Fatal(err)
	}
	next := req
	next.Slug = "after-stop"
	allocated, err := m.Create(next)
	if err != nil || allocated.Port == stopped.Port {
		t.Fatalf("stopped site's port was reused: %#v, %v", allocated, err)
	}
	for port := range ports {
		conflict := validRequest(t)
		conflict.Slug = "explicit-conflict"
		conflict.Port = port
		if _, err := m.Create(conflict); !errors.Is(err, ErrExists) {
			t.Fatalf("reserved port %d accepted: %v", port, err)
		}
		break
	}
}

func TestAutomaticPortCannotBeCombinedWithExplicitPort(t *testing.T) {
	req := validRequest(t)
	req.AutoPort = true
	if err := validate(req, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("automatic and explicit port accepted: %v", err)
	}
	req.Port = 0
	req.AutoPort = false
	if err := validate(req, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing port accepted: %v", err)
	}
}

func TestContainerReadinessUsesProjectContainerAndDoesNotPassWorkerToken(t *testing.T) {
	t.Setenv("AERIS_API_TOKEN", "a-secret-worker-token-that-is-long-enough")
	runner := &fakeRunner{}
	m := newTestManager(t, runner)
	rec := record{Site: Site{Application: "meros", Slug: "example", Port: 8082}, Project: "aeris-example"}
	if err := m.waitForContainerSite(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if len(runner.args) != 1 || !contains(runner.args[0], "exec") ||
		!contains(runner.args[0], "aeris-example") || !contains(runner.args[0], appService) {
		t.Fatalf("unexpected readiness command: %#v", runner.args)
	}
	if contains(runner.envs[0], "AERIS_API_TOKEN=a-secret-worker-token-that-is-long-enough") {
		t.Fatal("worker token was passed to container readiness command")
	}
}

func TestManagedEnvironmentMetadata(t *testing.T) {
	t.Setenv("AERIS_MANAGED", "false")
	t.Setenv("AERIS_ENVIRONMENT_TYPE", "incorrect-host-value")
	t.Setenv("AERIS_DEMO_LIFETIME_SECONDS", "999")
	t.Setenv("AERIS_DEMO_STARTED_AT", "999")
	t.Setenv("AERIS_DEMO_EXPIRES_AT", "999")
	t.Setenv("COMPOSE_PROFILES", "development")
	m := newTestManager(t, &fakeRunner{})
	for _, tc := range []struct {
		environment string
		want        string
	}{
		{"", "dev"},
		{"development", "dev"},
		{"staging", "stage"},
		{"production", "production"},
	} {
		t.Run(tc.environment, func(t *testing.T) {
			env := m.environment(record{Site: Site{Application: "meros", Environment: tc.environment}}, Request{})
			if !contains(env, "AERIS_MANAGED=true") || !contains(env, "AERIS_ENVIRONMENT_TYPE="+tc.want) {
				t.Fatalf("managed environment metadata missing for %q", tc.environment)
			}
			if contains(env, "AERIS_MANAGED=false") || contains(env, "AERIS_ENVIRONMENT_TYPE=incorrect-host-value") {
				t.Fatal("worker-host metadata leaked into the site environment")
			}
			for _, name := range []string{"AERIS_DEMO_LIFETIME_SECONDS", "AERIS_DEMO_STARTED_AT", "AERIS_DEMO_EXPIRES_AT"} {
				if !contains(env, name+"=") || contains(env, name+"=999") {
					t.Fatal("demo countdown metadata leaked into a normal site")
				}
			}
			original := tc.environment
			if original == "" {
				original = "development"
			}
			if !contains(env, "SITE_ENVIRONMENT="+original) {
				t.Fatal("existing Meros environment name changed")
			}
			profile := ""
			if original == "development" {
				profile = "development"
			}
			if !contains(env, "COMPOSE_PROFILES="+profile) {
				t.Fatal("incorrect development tools profile")
			}
		})
	}
}

func TestSiteOwnershipIDsAreValidated(t *testing.T) {
	t.Setenv("AERIS_SITE_UID", "501")
	t.Setenv("AERIS_SITE_GID", "20")
	m := newTestManager(t, &fakeRunner{})
	env := m.environment(record{}, Request{})
	if !contains(env, "SITE_UID=501") || !contains(env, "SITE_GID=20") {
		t.Fatal("configured site ownership was not passed to Compose")
	}
	managed := m.environment(record{
		Site:    Site{Application: "meros", Slug: "example"},
		Project: "aeris-example-012345abcdef",
	}, Request{})
	for _, value := range []string{
		"AERIS_NETWORK_NAME=aeris-example-012345abcdef-net",
		"AERIS_NETWORK_BRIDGE=aeris012345abcd",
		"AERIS_CONTAINER_RUNTIME=runc",
	} {
		if !contains(managed, value) {
			t.Errorf("managed Compose environment missing %q", value)
		}
	}
	for _, invalid := range []string{"0", "-1", "invalid"} {
		t.Setenv("AERIS_SITE_UID", invalid)
		if _, err := siteID("AERIS_SITE_UID"); err == nil {
			t.Fatalf("site ID %q was accepted", invalid)
		}
	}
}

func TestGitThemeUsesAllowedCredentialFreeRepositoryOnlyForSetup(t *testing.T) {
	runner := &fakeRunner{}
	m := newTestManager(t, runner)
	req := validRequest(t)
	req.Source = "git"
	req.SourceRepository = "https://github.com/example/theme.git"
	req.SourceRef = "feature/example"
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	if len(runner.envs) != 3 || !contains(runner.envs[1], "SITE_SOURCE=git") ||
		!contains(runner.envs[1], "SITE_SOURCE_REPOSITORY="+req.SourceRepository) ||
		!contains(runner.envs[1], "SITE_SOURCE_REF="+req.SourceRef) ||
		contains(runner.envs[0], "SITE_SOURCE_REPOSITORY="+req.SourceRepository) ||
		contains(runner.envs[2], "SITE_SOURCE_REPOSITORY="+req.SourceRepository) {
		t.Fatal("repository settings were not confined to setup")
	}
}

func TestGitThemeRejectsCredentialsUnapprovedHostsAndInvalidInputs(t *testing.T) {
	hosts, err := allowedGitHosts("github.com,git.example.test")
	if err != nil {
		t.Fatal(err)
	}
	req := validRequest(t)
	req.Source = "git"
	for _, repo := range []string{
		"https://token@github.com/example/theme.git",
		"https://github.com/example/theme.git?token=secret",
		"http://github.com/example/theme.git",
		"https://github.com:443/example/theme.git",
		"https://127.0.0.1/example/theme.git",
		"https://evil.example/example/theme.git",
		"https://github.com/example/%74heme.git",
	} {
		req.SourceRepository = repo
		if err := validate(req, hosts); !errors.Is(err, ErrInvalid) || strings.Contains(err.Error(), "secret") {
			t.Fatalf("repository %q accepted or exposed: %v", repo, err)
		}
	}
	req.SourceRepository = "https://git.example.test/group/theme.git"
	req.SourceRef = "bad..ref"
	if err := validate(req, hosts); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid ref accepted: %v", err)
	}
	req.SourceRef = ""
	if err := validate(req, hosts); err != nil {
		t.Fatalf("allowed repository rejected: %v", err)
	}
	req.Source = "composer"
	if err := validate(req, hosts); !errors.Is(err, ErrInvalid) {
		t.Fatalf("repository accepted for Composer source: %v", err)
	}
	if _, err := allowedGitHosts("github.com,127.0.0.1"); err == nil {
		t.Fatal("IP address accepted as Git host")
	}
}

func TestProvisionFailureIsRecordedWithoutDeletingData(t *testing.T) {
	m := newTestManager(t, &fakeRunner{err: errors.New("setup failed")})
	req := validRequest(t)
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	site, err := m.Get(req.Slug)
	if err != nil || site.Status != "failed" || site.Error == "" {
		t.Fatalf("Get = %#v, %v", site, err)
	}
	if _, err := os.Stat(filepath.Join(m.root, req.Slug, "files")); err != nil {
		t.Fatalf("site files removed: %v", err)
	}
}

func TestRejectInvalidAndAlreadyUsedPaths(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	req := validRequest(t)
	req.Slug = "../unsafe"
	if _, err := m.Create(req); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid slug error = %v", err)
	}
	req.Slug = "occupied"
	if err := os.Mkdir(filepath.Join(m.root, req.Slug), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create(req); err == nil {
		t.Fatal("existing unrecognized directory was accepted")
	}
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

// testRuntimeManifest returns a valid release manifest whose images are pinned
// to a fake digest built from character.
func testRuntimeManifest(character, version, series, database string) runtimerelease.Manifest {
	digest := "sha256:" + strings.Repeat(character, 64)
	if database == "" {
		database = "docker.io/library/mariadb@" + digest
	}
	manifest := runtimerelease.Manifest{SchemaVersion: runtimerelease.SchemaVersion, Version: version,
		SourceCommit: strings.Repeat("b", 40), SiteUID: 33, SiteGID: 33, MariaDBSeries: series,
		Images: map[string]string{"mariadb": database}, Applications: map[string]runtimerelease.ApplicationImages{}}
	for _, role := range runtimerelease.SharedImages {
		manifest.Images[role] = runtimerelease.ImageName("", role) + "@" + digest
	}
	for _, app := range apps.IDs() {
		manifest.Applications[app] = runtimerelease.ApplicationImages{
			Runtime: runtimerelease.ImageName(app, "runtime") + "@" + digest,
			Setup:   runtimerelease.ImageName(app, "setup") + "@" + digest,
		}
	}
	return manifest
}

// testReleaseTemplates returns the repository's source templates as published in a release.
func testReleaseTemplates(t *testing.T) map[string]runtimerelease.File {
	t.Helper()
	files, err := stack.Load(testTemplates(t))
	if err != nil {
		t.Fatal(err)
	}
	return files
}
