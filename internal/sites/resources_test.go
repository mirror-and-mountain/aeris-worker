package sites

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestSizeAdvertisingEnvironmentDoesNotAffectStartup(t *testing.T) {
	t.Setenv("AERIS_SIZE_PRESETS", "invalid")
	t.Setenv("AERIS_SIZE_PROFILES_FILE", "/nonexistent/profiles.json")
	m := newTestManager(t, &fakeRunner{})
	status, err := m.ResourceStatus()
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"size_profiles"`) || strings.Contains(string(data), `"size_presets"`) {
		t.Fatalf("status includes removed size advertising: %s", data)
	}
}

func TestResourceStatusReportsNewEnvironmentOverhead(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	for _, enabled := range []bool{false, true} {
		m.dnsEnabled = enabled
		status, err := m.ResourceStatus()
		if err != nil {
			t.Fatal(err)
		}
		expected := ServiceLimit{}
		if enabled {
			expected = dnsProxyResourceLimit
		}
		if status.NewEnvironmentOverhead != expected {
			t.Fatalf("managed DNS %t: got %#v, want %#v", enabled, status.NewEnvironmentOverhead, expected)
		}
	}
}

func TestReportedHostnameUsesRuntimeOrConfiguredServer(t *testing.T) {
	t.Setenv("AERIS_WORKER_HOSTNAME", "")
	expected, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	m := newTestManager(t, &fakeRunner{})
	status, err := m.ResourceStatus()
	if err != nil || status.Hostname != expected {
		t.Fatalf("runtime hostname not reported: %#v %v", status, err)
	}
	t.Setenv("AERIS_WORKER_HOSTNAME", "server.example")
	if name, err := reportedHostname(); err != nil || name != "server.example" {
		t.Fatalf("configured hostname not reported: %q %v", name, err)
	}
	for _, invalid := range []string{"bad\nhost", " host", strings.Repeat("x", 256)} {
		t.Setenv("AERIS_WORKER_HOSTNAME", invalid)
		if _, err := reportedHostname(); err == nil {
			t.Fatalf("accepted invalid hostname %q", invalid)
		}
	}
}

func TestConfiguredBudgetRespectsExistingReservations(t *testing.T) {
	t.Setenv("AERIS_XFS_QUOTAS", "")
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "example"), 0700); err != nil {
		t.Fatal(err)
	}
	allocation := DefaultAllocation("development")
	limits, err := allocation.total("development")
	if err != nil {
		t.Fatal(err)
	}
	manager := &Manager{root: root}
	rec := record{Site: Site{Application: "meros", Slug: "example", Environment: "development", Resources: allocation}, Project: "example"}
	if err := manager.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	lock, err := AcquireWorkerDataLock(root)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := ValidateConfiguredBudgetLocked(lock, limits, 0, nil, 0, 0, nil); err != nil {
		t.Fatalf("valid budget rejected: %v", err)
	}
	if err := ValidateConfiguredBudgetLocked(lock, ServiceLimit{limits.CPUMillis - 1, limits.MemoryMB}, 0, nil, 0, 0, nil); err == nil {
		t.Fatal("accepted a budget below existing reservations")
	}
	if err := os.Mkdir(filepath.Join(root, "second"), 0700); err != nil {
		t.Fatal(err)
	}
	rec.Slug = "second"
	if err := manager.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := ValidateConfiguredBudgetLocked(lock, ServiceLimit{limits.CPUMillis * 2, limits.MemoryMB * 2}, 0, nil, 0, 0, nil); err != nil {
		t.Fatalf("valid budget for two environments rejected: %v", err)
	}
	if err := ValidateConfiguredBudgetLocked(lock, ServiceLimit{limits.CPUMillis * 2, limits.MemoryMB * 2}, 1, nil, 0, 0, nil); err == nil {
		t.Fatal("accepted a count limit below installed environments")
	}
	if err := ValidateConfiguredBudgetLocked(lock, ServiceLimit{limits.CPUMillis * 2, limits.MemoryMB * 2}, 2, nil, 0, 0, nil); err != nil {
		t.Fatalf("exact environment count limit rejected: %v", err)
	}
	if err := ValidateConfiguredBudgetLocked(lock, ServiceLimit{limits.CPUMillis * 2, limits.MemoryMB * 2}, 0, EnvironmentTypeLimits{"development": 1}, 0, 0, nil); err == nil {
		t.Fatal("accepted a type limit below installed environments")
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ValidateConfiguredBudgetLocked(lock, limits, 0, nil, 0, 0, nil); err == nil {
		t.Fatal("accepted a released worker data lock")
	}
}

func TestConfiguredEnvironmentLimitRejectsInvalidValues(t *testing.T) {
	for _, invalid := range []string{"-1", "1000001", "invalid"} {
		t.Setenv("AERIS_MAX_ENVIRONMENTS", invalid)
		if _, err := configuredEnvironmentLimit(); err == nil {
			t.Fatalf("accepted invalid environment limit %q", invalid)
		}

	}
	t.Setenv("AERIS_MAX_ENVIRONMENTS", "3")
	if limit, err := configuredEnvironmentLimit(); err != nil || limit != 3 {
		t.Fatalf("valid environment limit rejected: %d %v", limit, err)
	}
}

func TestConfiguredHostingSizePolicyValidatesCommitments(t *testing.T) {
	t.Setenv("AERIS_XFS_QUOTAS", "")
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	allocation := DefaultAllocation("development")
	total, err := allocation.total("development")
	if err != nil {
		t.Fatal(err)
	}
	manager := &Manager{root: root}
	for _, slug := range []string{"first", "second"} {
		if err := os.Mkdir(filepath.Join(root, slug), 0700); err != nil {
			t.Fatal(err)
		}
		rec := record{Site: Site{Application: "meros", Slug: slug, Environment: "development", SizeID: "basic", Resources: allocation}, Project: slug}
		if err := manager.writeRecord(rec); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := AcquireWorkerDataLock(root)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	budget := ServiceLimit{total.CPUMillis * 2, total.MemoryMB * 2}
	policy := HostingSizePolicy{"development": {"basic": {MaxEnvironments: 1, Resources: allocation}}}
	if err := ValidateConfiguredBudgetLocked(lock, budget, 0, nil, 0, 0, policy); err == nil {
		t.Fatal("accepted a hosting size limit below existing commitments")
	}
	policy["development"]["basic"] = HostingSizeRule{MaxEnvironments: 2, Resources: allocation}
	if err := ValidateConfiguredBudgetLocked(lock, budget, 0, nil, 0, 0, policy); err != nil {
		t.Fatalf("rejected exact hosting size limit: %v", err)
	}
	delete(policy["development"], "basic")
	policy["development"]["other"] = HostingSizeRule{Resources: allocation}
	if err := ValidateConfiguredBudgetLocked(lock, budget, 0, nil, 0, 0, policy); err == nil {
		t.Fatal("accepted an unclassified existing environment")
	}
}

func TestParseHostingSizePolicy(t *testing.T) {
	policy := HostingSizePolicy{"development": {"basic": {MaxEnvironments: 2, Resources: DefaultAllocation("development")}}}
	data, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseHostingSizePolicy(string(data))
	if err != nil || got["development"]["basic"] != policy["development"]["basic"] {
		t.Fatalf("valid policy rejected: %#v %v", got, err)
	}
	for _, value := range []string{"null", "[]", `{"unknown":{}}`, `{"development":{"bad size":{"max_environments":1}}}`, `{} {}`} {
		if _, err := ParseHostingSizePolicy(value); err == nil {
			t.Fatalf("accepted invalid policy: %s", value)
		}
	}
}

func TestConfiguredEnvironmentTypeLimits(t *testing.T) {
	t.Setenv("AERIS_MAX_DEVELOPMENT_ENVIRONMENTS", "2")
	limits, err := configuredEnvironmentTypeLimits()
	if err != nil || limits["development"] != 2 {
		t.Fatalf("valid type limit rejected: %#v %v", limits, err)
	}
	for _, invalid := range []string{"-1", "1000001", "invalid"} {
		t.Setenv("AERIS_MAX_STAGING_ENVIRONMENTS", invalid)
		if _, err := configuredEnvironmentTypeLimits(); err == nil {
			t.Fatalf("accepted invalid type limit %q", invalid)
		}
	}
	if err := (EnvironmentTypeLimits{"other": 1}).Validate(); err == nil {
		t.Fatal("accepted unknown environment type")
	}
}

func TestConfiguredBudgetValidatesSiteIdentities(t *testing.T) {
	t.Setenv("AERIS_XFS_QUOTAS", "")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "getent"), []byte("#!/bin/sh\nexit 2\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	allocation := DefaultAllocation("development")
	limits, err := allocation.total("development")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, root string, rec *record)
		start  uint32
		end    uint32
		valid  bool
	}{
		{name: "valid", start: 540000, end: 540002, valid: true},
		{name: "range mismatch", start: 540000, end: 540003},
		{name: "range disabled", start: 0, end: 0},
		{name: "missing registry", start: 540000, end: 540002, change: func(t *testing.T, root string, _ *record) {
			if err := os.Remove(filepath.Join(root, siteIdentityFile)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "missing marker", start: 540000, end: 540002, change: func(t *testing.T, root string, _ *record) {
			if err := os.Remove(filepath.Join(root, siteIdentityMarker)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "corrupt registry", start: 540000, end: 540002, change: func(t *testing.T, root string, _ *record) {
			if err := os.WriteFile(filepath.Join(root, siteIdentityFile), []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "mismatched journal", start: 540000, end: 540002, change: func(t *testing.T, root string, _ *record) {
			if err := os.WriteFile(filepath.Join(root, siteIdentityJournal), []byte(siteIdentityJournalHeader), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "wrong owner", start: 540000, end: 540002, change: func(_ *testing.T, _ string, rec *record) {
			rec.Identity.ID++
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.Chmod(root, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(root, "example"), 0700); err != nil {
				t.Fatal(err)
			}
			registry := siteIdentityRegistry{Start: 540000, End: 540002, Next: 540001, Reservations: map[string]string{"540000": "example"}}
			if err := writePrivateJSON(root, siteIdentityMarker, true); err != nil {
				t.Fatal(err)
			}
			if err := writePrivateJSON(root, siteIdentityFile, registry); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, siteIdentityJournal), []byte(siteIdentityJournalHeader+"\n540000 example"), 0600); err != nil {
				t.Fatal(err)
			}
			rec := record{Site: Site{Application: "meros", Slug: "example", Environment: "development", Resources: allocation}, Project: "example", Identity: &siteIdentity{ID: 540000}}
			if tc.change != nil {
				tc.change(t, root, &rec)
			}
			if err := (&Manager{root: root}).writeRecord(rec); err != nil {
				t.Fatal(err)
			}
			lock, err := AcquireWorkerDataLock(root)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			err = ValidateConfiguredBudgetLocked(lock, limits, 0, nil, tc.start, tc.end, nil)
			if (err == nil) != tc.valid {
				t.Fatalf("budget validation returned %v, valid=%v", err, tc.valid)
			}
			if tc.valid {
				if err := ValidateConfiguredBudgetLocked(lock, ServiceLimit{limits.CPUMillis, limits.MemoryMB - 1}, 0, nil, tc.start, tc.end, nil); err == nil {
					t.Fatal("accepted a budget below the isolated site's reservation")
				}
			}
		})
	}
}

func TestConfiguredBudgetDoesNotInitializeSiteIdentities(t *testing.T) {
	t.Setenv("AERIS_XFS_QUOTAS", "")
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := AcquireWorkerDataLock(root)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := ValidateConfiguredBudgetLocked(lock, ServiceLimit{1000, 1024}, 0, nil, 540000, 540002, nil); err != nil {
		t.Fatalf("valid budget on an uninitialized worker rejected: %v", err)
	}
	for _, name := range []string{siteIdentityMarker, siteIdentityFile, siteIdentityJournal} {
		if _, err := os.Lstat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("budget validation changed identity state %s: %v", name, err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "example"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := ValidateConfiguredBudgetLocked(lock, ServiceLimit{1000, 1024}, 0, nil, 540000, 540002, nil); err == nil {
		t.Fatal("accepted a populated worker without identity state")
	}
}

func TestResourceAdmissionIsAtomicAndRetainsUntilPurge(t *testing.T) {
	runner := &fakeRunner{}
	m := newTestManager(t, runner)
	total, err := DefaultAllocation("production").total("production")
	if err != nil {
		t.Fatal(err)
	}
	m.hostBudget = total
	requests := []Request{validRequest(t), validRequest(t)}
	for i := range requests {
		allocation := DefaultAllocation("production")
		requests[i].Environment, requests[i].Resources = "production", &allocation
		requests[i].Slug = []string{"first", "second"}[i]
		requests[i].AutoPort, requests[i].Port = true, 0
	}
	var wg sync.WaitGroup
	results := make([]error, 2)
	for i := range requests {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, results[i] = m.Create(requests[i])
		}(i)
	}
	wg.Wait()
	m.jobs.Wait()
	winner := ""
	for i, err := range results {
		if err == nil {
			if winner != "" {
				t.Fatal("two concurrent requests exceeded capacity")
			}
			winner = requests[i].Slug
		} else if !errors.Is(err, ErrConflict) {
			t.Fatalf("unexpected admission error: %v", err)
		}
	}
	if winner == "" {
		t.Fatal("neither request was admitted")
	}
	if _, err := m.Operate(winner, "stop"); err != nil {
		t.Fatal(err)
	}
	if status, err := m.ResourceStatus(); err != nil || status.Reserved != total || status.Remaining != (ServiceLimit{}) {
		t.Fatalf("stopped site lost reservation: %#v %v", status, err)
	}
	runner.err = errors.New("teardown uncertain")
	if err := m.Purge(winner, winner); err == nil {
		t.Fatal("purge unexpectedly succeeded")
	}
	if status, err := m.ResourceStatus(); err != nil || status.Reserved != total {
		t.Fatalf("failed teardown lost reservation: %#v %v", status, err)
	}
	runner.err = nil
	if err := m.Purge(winner, winner); err != nil {
		t.Fatal(err)
	}
	if status, err := m.ResourceStatus(); err != nil || status.Reserved != (ServiceLimit{}) {
		t.Fatalf("confirmed teardown retained reservation: %#v %v", status, err)
	}
}

func TestResourceAllocationIncludesOnlyApplicableServices(t *testing.T) {
	dev, err := DefaultAllocation("development").total("development")
	if err != nil {
		t.Fatal(err)
	}
	stage := DefaultAllocation("staging")
	other, err := stage.total("staging")
	if err != nil || dev.CPUMillis <= other.CPUMillis || dev.MemoryMB <= other.MemoryMB {
		t.Fatalf("development sidecars not reserved: %#v %#v %v", dev, other, err)
	}
	stage.Editor = ServiceLimit{100, 100}
	if _, err := stage.total("staging"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("staging accepted development editor allocation: %v", err)
	}
	stage = DefaultAllocation("staging")
	stage.Database.MemoryMB = 0
	if _, err := stage.total("staging"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("accepted unlimited database: %v", err)
	}
}

func TestUnconfiguredBudgetRejectsPlacement(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	m.hostBudget = ServiceLimit{}
	req := validRequest(t)
	if _, err := m.Create(req); !errors.Is(err, ErrConflict) {
		t.Fatalf("unconfigured host admitted site: %v", err)
	}
}

type capacityRunner struct{ info string }

func TestHostCapacityBudgetsRespectExactHeadroomBoundaries(t *testing.T) {
	host := HostCapacity{Capacity: ServiceLimit{8000, 16384}, Overhead: ServiceLimit{800, 1638}}
	if host.Usable() != (ServiceLimit{7200, 14746}) {
		t.Fatalf("headroom subtracted incorrectly: %#v", host.Usable())
	}
	if err := host.ValidateBudget(host.Usable()); err != nil {
		t.Fatalf("exact usable budget refused: %v", err)
	}
	for _, budget := range []ServiceLimit{{7201, 14746}, {7200, 14747}, {0, 1024}, {1000, 0}} {
		if err := host.ValidateBudget(budget); err == nil {
			t.Fatalf("invalid host budget accepted: %#v", budget)
		}
	}
}

func TestHostCapacityInspectionSupportsDockerAndPodmanWithoutDroppingEnforcement(t *testing.T) {
	for _, data := range []string{
		`{"NCPU":8,"MemTotal":17179869184,"MemoryLimit":true,"CpuCfsQuota":true}`,
		`{"host":{"cpus":8,"memTotal":17179869184,"cgroupControllers":["cpu","memory"]}}`,
	} {
		host, err := InspectHostCapacity([]byte(data))
		if err != nil {
			t.Fatal(err)
		}
		if host.Capacity.CPUMillis <= 0 || host.Capacity.CPUMillis > 8000 || host.Capacity.MemoryMB <= 0 || host.Capacity.MemoryMB > 16384 {
			t.Fatalf("effective capacity invalid: %#v", host)
		}
		if host.Overhead.CPUMillis != max(host.Capacity.CPUMillis/10, 250) || host.Overhead.MemoryMB != max(host.Capacity.MemoryMB/10, 256) {
			t.Fatalf("required headroom lost: %#v", host)
		}
	}
	for _, data := range []string{`{}`, `not JSON`, `{"host":{"cpus":8,"memTotal":17179869184,"cgroupControllers":["cpu"]}}`} {
		if _, err := InspectHostCapacity([]byte(data)); err == nil {
			t.Fatalf("unverifiable daemon capacity accepted: %s", data)
		}
	}
}

func (r capacityRunner) Run(_ context.Context, _ string, _ []string, _ []string, output io.Writer) error {
	_, err := io.WriteString(output, r.info)
	return err
}

func TestResourceBudgetRequiresDaemonEnforcement(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	t.Setenv("AERIS_HOST_CPU_MILLIS", "1000")
	t.Setenv("AERIS_HOST_MEMORY_MB", "1024")
	m.runner = capacityRunner{info: `{"NCPU":8,"MemTotal":8589934592,"MemoryLimit":false,"CpuCfsQuota":true}`}
	if err := m.configureHostBudget(); err == nil || !strings.Contains(err.Error(), "enforcement") {
		t.Fatalf("unsupported daemon was accepted: %v", err)
	}
}

func TestResourceEnvironmentIncludesEveryServiceLimit(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	rec := record{Site: Site{Application: "meros", Environment: "development", Resources: DefaultAllocation("development")}}
	env := m.environment(rec, Request{})
	for _, entry := range []string{
		"AERIS_APP_CPUS=1.000", "AERIS_APP_MEMORY=1024m",
		"AERIS_DATABASE_CPUS=0.500", "AERIS_DATABASE_MEMORY=512m",
		"AERIS_SETUP_CPUS=0.500", "AERIS_SETUP_MEMORY=512m", "AERIS_SSH_CPUS=0.250",
		"AERIS_EDITOR_CPUS=0.500", "AERIS_TEST_DB_CPUS=0.250",
	} {
		if !contains(env, entry) {
			t.Errorf("missing limit %s", entry)
		}
	}
	credit, err := reservationCredit(rec)
	if err != nil {
		t.Fatal(err)
	}
	if credit.CPUMillis != 2500 || credit.MemoryMB != 2816 {
		t.Fatalf("lending setup capacity changed the reservation: %+v", credit)
	}
}

func TestResourceEditRequiresStoppedCapacityAndKeepsReservation(t *testing.T) {
	runner := &runtimeRunner{output: `[{"Service":"app","State":"exited"},{"Service":"database","State":"exited"}]`}
	m := newTestManager(t, runner)
	rec := runtimeFixture(t, m, "stopped")
	rec.Environment = "staging"
	rec.Resources = DefaultAllocation("staging")
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	old, _ := rec.Resources.total(rec.Environment)
	m.hostBudget = old
	increase := rec.Resources
	increase.App.MemoryMB++
	if _, err := m.UpdateResources(rec.Slug, increase); !errors.Is(err, ErrConflict) {
		t.Fatalf("capacity increase accepted: %v", err)
	}
	decrease := rec.Resources
	decrease.App.MemoryMB -= 100
	if _, err := m.UpdateResources(rec.Slug, decrease); err != nil {
		t.Fatal(err)
	}
	status, err := m.ResourceStatus()
	decreased, _ := decrease.total(rec.Environment)
	if err != nil || status.Reserved != decreased || status.Remaining != (ServiceLimit{
		CPUMillis: m.hostBudget.CPUMillis - decreased.CPUMillis,
		MemoryMB:  m.hostBudget.MemoryMB - decreased.MemoryMB,
	}) {
		t.Fatalf("wrong reservation after edit: %#v %v", status, err)
	}
	runner.output = `[{"Service":"app","State":"running"},{"Service":"database","State":"running"}]`
	if _, err := m.UpdateResources(rec.Slug, decrease); !errors.Is(err, ErrConflict) {
		t.Fatalf("running containers accepted edit: %v", err)
	}
}

func TestUnsupportedDiskQuotaFailsClosed(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	req := validRequest(t)
	allocation := DefaultAllocation("development")
	allocation.DiskMB = 1024
	req.Resources = &allocation
	if _, err := m.Create(req); !errors.Is(err, ErrConflict) {
		t.Fatalf("unsupported disk limit was accepted: %v", err)
	}
}

func TestPlacementRequiresExplicitDiskChoice(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	req := validRequest(t)
	req.Resources = nil
	if _, err := m.Create(req); !errors.Is(err, ErrInvalid) {
		t.Fatalf("implicit resource allocation accepted: %v", err)
	}
	var allocation ResourceAllocation
	if err := json.Unmarshal([]byte(`{"app":{"cpu_millis":500,"memory_mb":512}}`), &allocation); err == nil {
		t.Fatal("omitted disk choice was accepted")
	}
	data, err := json.Marshal(DefaultAllocation("development"))
	if err != nil || json.Unmarshal(data, &allocation) != nil || allocation.DiskMB != 0 {
		t.Fatalf("explicit unlimited choice was rejected: %v", err)
	}
}

func TestLegacyUnallocatedRecordCanBePurgedWithoutBecomingAReservation(t *testing.T) {
	runner := &fakeRunner{err: errors.New("teardown uncertain")}
	m := newTestManager(t, runner)
	rec := runtimeFixture(t, m, "stopped")
	if err := m.Purge(rec.Slug, rec.Slug); err == nil {
		t.Fatal("failed teardown reported success")
	}
	rec, err := m.readRecord(rec.Slug)
	if err != nil || rec.Resources != (ResourceAllocation{}) {
		t.Fatalf("legacy record gained a false reservation: %#v %v", rec.Resources, err)
	}
	if _, err := m.ResourceStatus(); err == nil {
		t.Fatal("legacy record did not fence placement")
	}
	runner.err = nil
	if err := m.Purge(rec.Slug, rec.Slug); err != nil {
		t.Fatalf("legacy record could not be purged: %v", err)
	}
}

type fakeQuota struct {
	prepareError error
	resizeError  error
	clearError   error
	directories  []string
	cleared      bool
}

func (q *fakeQuota) nextID(_ map[uint32]bool) (uint32, error) { return 100, nil }
func (q *fakeQuota) prepare(_ uint32, _ int64, directories []string) error {
	q.directories = append([]string(nil), directories...)
	return q.prepareError
}
func (q *fakeQuota) assignDirectory(_ uint32, directory string) error {
	q.directories = append(q.directories, directory)
	return q.prepareError
}
func (q *fakeQuota) verify(_ uint32, _ int64, _ []string) error    { return nil }
func (q *fakeQuota) resize(_ uint32, _, _ int64, _ []string) error { return q.resizeError }
func (q *fakeQuota) clear(_ uint32, _ int64) error {
	if q.clearError != nil {
		return q.clearError
	}
	q.cleared = true
	return nil
}
func (q *fakeQuota) close() error { return nil }

func TestQuotaReservationCoversPersistentHomesAndDatabase(t *testing.T) {
	runner := &fakeRunner{}
	m := newTestManager(t, runner)
	q := &fakeQuota{}
	m.quota, m.diskBudgetMB = q, 3072
	m.siteUID, m.siteGID = strconv.Itoa(os.Getuid()), strconv.Itoa(os.Getgid())
	req := validRequest(t)
	allocation := DefaultAllocation("development")
	allocation.DiskMB = 1024
	req.Resources = &allocation
	site, err := m.Create(req)
	if err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	if len(runner.args) < 2 || !contains(runner.args[0], "chown") || !contains(runner.args[1], "setup") {
		t.Fatalf("quota-backed site ownership was not prepared before setup: %v", runner.args)
	}
	dir := filepath.Join(m.root, req.Slug)
	expected := []string{filepath.Join(dir, "files"), filepath.Join(dir, "database"), filepath.Join(dir, "editor-home"), filepath.Join(dir, "ssh-home")}
	if strings.Join(q.directories, ",") != strings.Join(expected, ",") {
		t.Fatalf("quota did not cover all persistent directories: %v", q.directories)
	}
	rec, err := m.readRecord(site.Slug)
	if err != nil || rec.QuotaState != "active" {
		t.Fatalf("quota not persisted: %#v %v", rec, err)
	}
	env := m.environment(rec, Request{})
	for _, entry := range []string{"SITE_DB_STORAGE=" + expected[1], "SITE_EDITOR_HOME_STORAGE=" + expected[2], "SITE_SSH_HOME_STORAGE=" + expected[3]} {
		if !contains(env, entry) {
			t.Errorf("missing quota-backed mount %s", entry)
		}
	}
	if err := m.Purge(site.Slug, site.Slug); err != nil || !q.cleared {
		t.Fatalf("confirmed quota teardown failed: %v", err)
	}
}

func TestUncertainQuotaSetupBlocksPlacementAndPurge(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	m.quota, m.diskBudgetMB = &fakeQuota{prepareError: errors.New("uncertain")}, 3072
	m.siteUID, m.siteGID = strconv.Itoa(os.Getuid()), strconv.Itoa(os.Getgid())
	req := validRequest(t)
	allocation := DefaultAllocation("development")
	allocation.DiskMB = 1024
	req.Resources = &allocation
	if _, err := m.Create(req); err == nil {
		t.Fatal("uncertain quota setup succeeded")
	}

	rec, err := m.readRecord(req.Slug)
	if err != nil || rec.QuotaState != "applying" {
		t.Fatalf("uncertain reservation was lost: %#v %v", rec, err)
	}
	if _, err := m.ResourceStatus(); err == nil {
		t.Fatal("uncertain quota permitted more placement")
	}
	if err := m.Purge(req.Slug, req.Slug); !errors.Is(err, ErrConflict) {
		t.Fatalf("uncertain quota allowed deletion: %v", err)
	}
}

func TestQuotaResizeChecksBudgetAndFencesUncertainOutcome(t *testing.T) {
	runner := &runtimeRunner{output: `[{"Service":"app","State":"exited"},{"Service":"database","State":"exited"}]`}
	m := newTestManager(t, runner)
	q := &fakeQuota{}
	m.quota, m.diskBudgetMB = q, 1200
	rec := runtimeFixture(t, m, "stopped")
	rec.Environment = "staging"
	rec.Resources = DefaultAllocation("staging")
	rec.Resources.DiskMB, rec.QuotaProjectID, rec.QuotaState = 1000, 100, "active"
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	next := rec.Resources
	next.DiskMB = 1300
	if _, err := m.UpdateResources(rec.Slug, next); !errors.Is(err, ErrConflict) {
		t.Fatalf("disk overcommit was accepted: %v", err)
	}
	next.DiskMB = 1100
	if _, err := m.UpdateResources(rec.Slug, next); err != nil {
		t.Fatal(err)
	}
	status, err := m.ResourceStatus()
	if err != nil || status.DiskReservedMB != 1100 || status.DiskRemainingMB != 100 {
		t.Fatalf("wrong disk reservation after resize: %#v %v", status, err)
	}
	q.resizeError = errors.New("unknown outcome")
	next.DiskMB = 1000
	if _, err := m.UpdateResources(rec.Slug, next); err == nil {
		t.Fatal("uncertain resize was accepted")
	}
	rec, err = m.readRecord(rec.Slug)
	if err != nil || rec.QuotaState != "updating" || rec.Resources.DiskMB != 1100 {
		t.Fatalf("uncertain resize lost prior reservation: %#v %v", rec, err)
	}
	if _, err := m.ResourceStatus(); err == nil {
		t.Fatal("uncertain resize did not fence admission")
	}
}

func TestOptionalServicesCannotStartWhenReservationsExceedHostBudget(t *testing.T) {
	m := newTestManager(t, &sshRunner{})
	rec := editorFixture(t, m)
	total, err := rec.Resources.total(rec.Environment)
	if err != nil {
		t.Fatal(err)
	}
	m.hostBudget = ServiceLimit{CPUMillis: total.CPUMillis - 1, MemoryMB: total.MemoryMB}
	if _, err := m.StartThemeEditor(rec.Slug); !errors.Is(err, ErrConflict) {
		t.Fatalf("editor started over budget: %v", err)
	}
	if _, err := m.ConfigureSSH(rec.Slug, SSHRequest{PublicKeys: []string{testPublicKey(t)}}); !errors.Is(err, ErrConflict) {
		t.Fatalf("SSH started over budget: %v", err)
	}
}
