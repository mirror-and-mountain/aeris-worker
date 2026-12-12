package sites

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/backup"
)

type identityTestRunner struct {
	fakeRunner
	host    string
	options string
}

func (r *identityTestRunner) Run(ctx context.Context, engine string, args, env []string, output io.Writer) error {
	if len(args) > 0 && args[0] == "context" {
		host := r.host
		if host == "" {
			host = "unix:///var/run/docker.sock"
		}
		_, err := io.WriteString(output, host+"\n")
		return err
	}
	if len(args) > 0 && args[0] == "info" {
		options := r.options
		if options == "" {
			options = `["name=seccomp,profile=builtin"]`
		}
		_, err := io.WriteString(output, options)
		return err
	}
	return r.fakeRunner.Run(ctx, engine, args, env, output)
}

func TestSiteIdentityRejectsUnsupportedEngines(t *testing.T) {
	requireIdentityTestHost(t)
	for _, runner := range []*identityTestRunner{
		{host: "tcp://worker.example:2376"},
		{options: `["name=rootless"]`},
		{options: `["name=userns"]`},
		{options: `not-json`},
	} {
		m := &Manager{engine: "docker", ctx: context.Background(), runner: runner}
		if err := m.verifyIdentityEngine(); err == nil {
			t.Fatalf("unsupported engine accepted: %#v", runner)
		}
	}
	t.Setenv("DOCKER_HOST", "tcp://worker.example:2376")
	m := &Manager{engine: "docker", ctx: context.Background(), runner: &identityTestRunner{}}
	if err := m.verifyIdentityEngine(); err == nil {
		t.Fatal("remote Docker host override was accepted")
	}
}

func TestSiteIdentityRejectsMissingAccountLookup(t *testing.T) {
	requireIdentityTestHost(t)
	t.Setenv("PATH", t.TempDir())
	if err := hostIdentityAvailable(540000); err == nil {
		t.Fatal("missing host account lookup was accepted")
	}
}

func TestSiteIdentityWithLocalDocker(t *testing.T) {
	if os.Getenv("AERIS_TEST_IDENTITY_DOCKER") != "1" {
		t.Skip("set AERIS_TEST_IDENTITY_DOCKER=1 for disposable Docker identity verification")
	}
	requireIdentityTestHost(t)
	t.Setenv("AERIS_SITE_ID_START", "541000")
	t.Setenv("AERIS_SITE_ID_END", "541001")
	templates, err := filepath.Abs("../../deploy/wordpress")
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(context.Background(), filepath.Join(t.TempDir(), "worker"), templates, "docker")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	}()
	id, err := m.reserveSiteIdentity("identity-probe")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.validateSiteIdentity(record{Site: Site{Slug: "identity-probe"}, Identity: id}); err != nil {
		t.Fatal(err)
	}
}

func TestSiteIdentityRejectsExistingEnvironments(t *testing.T) {
	requireIdentityTestHost(t)
	t.Setenv("AERIS_SITE_ID_START", "540000")
	t.Setenv("AERIS_SITE_ID_END", "540002")
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "existing-site"), 0700); err != nil {
		t.Fatal(err)
	}
	m := &Manager{root: root, engine: "docker", ctx: context.Background(), runner: &identityTestRunner{}}
	if err := m.configureSiteIdentities(); err == nil {
		t.Fatal("enabled identities on a populated worker")
	}
	if _, err := os.Lstat(filepath.Join(root, siteIdentityMarker)); !os.IsNotExist(err) {
		t.Fatalf("rejected initialization left an identity marker: %v", err)
	}
}

func TestSiteIdentityRejectsRuntimeRegistryLoss(t *testing.T) {
	requireIdentityTestHost(t)
	t.Setenv("AERIS_SITE_ID_START", "540000")
	t.Setenv("AERIS_SITE_ID_END", "540002")
	root := t.TempDir()
	m := &Manager{root: root, engine: "docker", ctx: context.Background(), runner: &identityTestRunner{}}
	if err := m.configureSiteIdentities(); err != nil {
		t.Fatal(err)
	}
	id, err := m.reserveSiteIdentity("first")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, siteIdentityFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.reserveSiteIdentity("second"); err == nil {
		t.Fatal("allocated an identity after the registry disappeared")
	}
	if err := m.validateSiteIdentity(record{Site: Site{Slug: "first"}, Identity: id}); err == nil {
		t.Fatal("accepted an identity after the registry disappeared")
	}
	if _, err := os.Lstat(filepath.Join(root, siteIdentityFile)); !os.IsNotExist(err) {
		t.Fatalf("missing registry was recreated: %v", err)
	}
}

func TestSiteIdentityRejectsRuntimeRegistryRollback(t *testing.T) {
	requireIdentityTestHost(t)
	t.Setenv("AERIS_SITE_ID_START", "540000")
	t.Setenv("AERIS_SITE_ID_END", "540002")
	root := t.TempDir()
	m := &Manager{root: root, engine: "docker", ctx: context.Background(), runner: &identityTestRunner{}}
	if err := m.configureSiteIdentities(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, siteIdentityFile)
	initial, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	id, err := m.reserveSiteIdentity("first")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, initial, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.reserveSiteIdentity("second"); err == nil {
		t.Fatal("allocated an identity after the registry was rolled back")
	}
	if err := m.validateSiteIdentity(record{Site: Site{Slug: "first"}, Identity: id}); err == nil {
		t.Fatal("accepted an identity after the registry was rolled back")
	}
}

func TestSiteIdentityRejectsRegistryRollbackAfterRestart(t *testing.T) {
	requireIdentityTestHost(t)
	t.Setenv("AERIS_SITE_ID_START", "540000")
	t.Setenv("AERIS_SITE_ID_END", "540002")
	root := t.TempDir()
	manager := func() *Manager {
		return &Manager{root: root, engine: "docker", ctx: context.Background(), runner: &identityTestRunner{}}
	}
	m := manager()
	if err := m.configureSiteIdentities(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, siteIdentityFile)
	initial, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.reserveSiteIdentity("first"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, initial, 0600); err != nil {
		t.Fatal(err)
	}
	if err := manager().configureSiteIdentities(); err == nil {
		t.Fatal("accepted a registry rolled back while the worker was stopped")
	}
}

func TestSiteIdentityRejectsJournalLossOrUncommittedAllocation(t *testing.T) {
	requireIdentityTestHost(t)
	t.Setenv("AERIS_SITE_ID_START", "540000")
	t.Setenv("AERIS_SITE_ID_END", "540002")
	for _, action := range []string{"remove", "append"} {
		t.Run(action, func(t *testing.T) {
			root := t.TempDir()
			manager := func() *Manager {
				return &Manager{root: root, engine: "docker", ctx: context.Background(), runner: &identityTestRunner{}}
			}
			m := manager()
			if err := m.configureSiteIdentities(); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, siteIdentityJournal)
			if action == "remove" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else if err := m.appendSiteIdentityJournal(540000, "interrupted"); err != nil {
				t.Fatal(err)
			}
			if _, err := m.reserveSiteIdentity("second"); err == nil {
				t.Fatal("allocated an identity with an invalid journal")
			}
			if err := manager().configureSiteIdentities(); err == nil {
				t.Fatal("accepted an invalid journal after restart")
			}
		})
	}
}

func TestSiteIdentityConcurrentReservations(t *testing.T) {
	requireIdentityTestHost(t)
	t.Setenv("AERIS_SITE_ID_START", "540600")
	t.Setenv("AERIS_SITE_ID_END", "540607")
	m := &Manager{root: t.TempDir(), engine: "docker", ctx: context.Background(), runner: &identityTestRunner{}}
	if err := m.configureSiteIdentities(); err != nil {
		t.Fatal(err)
	}
	type result struct {
		id  *siteIdentity
		err error
	}
	results := make(chan result, 8)
	var workers sync.WaitGroup
	for i := 0; i < cap(results); i++ {
		workers.Add(1)
		go func(i int) {
			defer workers.Done()
			id, err := m.reserveSiteIdentity("concurrent-" + strconv.Itoa(i))
			results <- result{id: id, err: err}
		}(i)
	}
	workers.Wait()
	close(results)
	seen := make(map[uint32]bool)
	for result := range results {
		if result.err != nil || result.id == nil {
			t.Fatalf("reserve concurrent identity: %v", result.err)
		}
		if seen[result.id.ID] {
			t.Fatalf("identity %d was allocated twice", result.id.ID)
		}
		seen[result.id.ID] = true
	}
	restarted := &Manager{root: m.root, engine: "docker", ctx: context.Background(), runner: &identityTestRunner{}}
	if err := restarted.configureSiteIdentities(); err != nil {
		t.Fatalf("reload concurrently persisted identities: %v", err)
	}
	if len(restarted.identities.Reservations) != len(seen) {
		t.Fatal("concurrent reservations were not all persisted")
	}
}

func requireIdentityTestHost(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Skip("per-environment identities require privileged Linux")
	}
	t.Setenv("DOCKER_HOST", "")
}

func TestSiteIdentitiesPersistAndFailClosed(t *testing.T) {
	requireIdentityTestHost(t)
	if err := hostIdentityAvailable(0); err == nil {
		t.Fatal("host root identity was accepted")
	}
	t.Setenv("AERIS_SITE_ID_START", "540000")
	t.Setenv("AERIS_SITE_ID_END", "540002")
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	manager := func() *Manager {
		return &Manager{root: root, engine: "docker", ctx: context.Background(), runner: &identityTestRunner{}}
	}
	m := manager()
	if err := m.configureSiteIdentities(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".worker.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateWorkerDataDirectory(root); err != nil {
		t.Fatalf("identity files invalidated worker data: %v", err)
	}
	first, err := m.reserveSiteIdentity("first")
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.reserveSiteIdentity("second")
	if err != nil || first.ID == second.ID {
		t.Fatalf("reserve distinct identities: %#v %#v %v", first, second, err)
	}
	replacement, err := m.reserveSiteIdentity("first")
	if err != nil || replacement.ID == first.ID {
		t.Fatalf("recreated environment reused its former identity: %#v %v", replacement, err)
	}
	if _, err := m.reserveSiteIdentity("third"); err == nil {
		t.Fatal("exhausted identity range was accepted")
	}
	restarted := manager()
	if err := restarted.configureSiteIdentities(); err != nil {
		t.Fatal(err)
	}
	if err := restarted.validateSiteIdentity(record{Site: Site{Slug: "first"}, Identity: first}); err != nil {
		t.Fatal(err)
	}
	if err := restarted.validateSiteIdentity(record{Site: Site{Slug: "second"}, Identity: first}); err == nil {
		t.Fatal("another environment's identity was accepted")
	}
	if err := restarted.validateSiteIdentity(record{Site: Site{Slug: "first"}}); err == nil {
		t.Fatal("missing environment identity was accepted")
	}
	if err := restarted.validateSiteIdentity(record{Site: Site{Slug: "first"}, Identity: first, Runtime: &runtimeBinding{SiteUID: "33", SiteGID: "33"}}); err == nil {
		t.Fatal("mismatched runtime identity was accepted")
	}
	t.Setenv("AERIS_SITE_ID_END", "540003")
	if err := manager().configureSiteIdentities(); err == nil {
		t.Fatal("changed identity range was accepted")
	}
	t.Setenv("AERIS_SITE_ID_START", "")
	t.Setenv("AERIS_SITE_ID_END", "")
	if err := manager().configureSiteIdentities(); err == nil {
		t.Fatal("disabling a previously initialized identity range was accepted")
	}
	t.Setenv("AERIS_SITE_ID_START", "540000")
	t.Setenv("AERIS_SITE_ID_END", "540002")
	if err := os.Remove(filepath.Join(root, siteIdentityFile)); err != nil {
		t.Fatal(err)
	}
	if err := manager().configureSiteIdentities(); err == nil {
		t.Fatal("missing identity registry was recreated")
	}
}

func TestSiteIdentityAppliesToCreateAndDemo(t *testing.T) {
	requireIdentityTestHost(t)
	t.Setenv("AERIS_SITE_ID_START", "540100")
	t.Setenv("AERIS_SITE_ID_END", "540110")
	runner := &identityTestRunner{}
	root, templates := filepath.Join(t.TempDir(), "state"), t.TempDir()
	for _, name := range []string{"compose.yaml", "compose.setup.yaml", "compose.dev.yaml", "Dockerfile", "setup.sh", "deny-git.conf"} {
		if err := os.WriteFile(filepath.Join(templates, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	m, err := newManager(context.Background(), root, templates, "docker", runner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	m.hostBudget = ServiceLimit{CPUMillis: 1000000, MemoryMB: 1000000}
	m.checkReady = func(context.Context, record) error { return nil }
	req := validRequest(t)
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	created, err := m.readRecord(req.Slug)
	if err != nil || created.Identity == nil {
		t.Fatalf("read created environment identity: %#v %v", created.Identity, err)
	}
	id := strconv.FormatUint(uint64(created.Identity.ID), 10)
	if uid, gid := m.runtimeIDs(created); uid != id || gid != id || !contains(runner.args[0], id+":"+id) {
		t.Fatal("provisioning did not use the reserved identity")
	}
	if m.runtimeImage(created) != "aeris-site-runtime:"+id+"-"+id {
		t.Fatal("runtime image did not use the reserved identity")
	}
	allocation := DefaultAllocation("development")
	m.mu.Lock()
	demo, err := m.reserveRestoreSite("demo", RestoreCreate{ThemeSlug: "theme", Environment: "development", Title: "Demo", Resources: &allocation}, &demoRecord{})
	m.mu.Unlock()
	if err != nil || demo.Identity == nil || demo.Identity.ID == created.Identity.ID {
		t.Fatalf("reserve separate demo identity: %#v %v", demo.Identity, err)
	}
	demo.Status, demo.Operation = "operating", "restore"
	if err := m.writeRecord(demo); err != nil {
		t.Fatal(err)
	}
	source := demoTestRuntime(t, m, "a")
	if err := m.bindDemoRuntime(context.Background(), &demo, &backup.Runtime{Release: source, SiteUID: "1234", SiteGID: "1235"}); err != nil {
		t.Fatal(err)
	}
	demoID := strconv.FormatUint(uint64(demo.Identity.ID), 10)
	if demo.Runtime == nil || demo.Runtime.SiteUID != demoID || demo.Runtime.SiteGID != demoID {
		t.Fatal("demo inherited the backup owner's identity")
	}
	if !contains(m.environment(demo, Request{}), "SITE_UID="+demoID) {
		t.Fatal("demo container environment did not receive its identity")
	}
}
