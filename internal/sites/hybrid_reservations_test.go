package sites

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

func TestHybridReservationsReleaseOnlyConfirmedNonproduction(t *testing.T) {
	runner := &fakeRunner{}
	m := newTestManager(t, runner)
	req := validRequest(t)
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	allocation, _ := req.Resources.total("development")
	status, err := m.ResourceStatus()
	if err != nil || status.Reserved != allocation || !status.HybridReservations || status.FullSiteReservations {
		t.Fatalf("initial hybrid reservation: %#v %v", status, err)
	}
	stopped, err := m.Operate(req.Slug, "stop")
	if err != nil || stopped.ReservedResources == nil || stopped.ReservedResources.CPUMillis != 0 || stopped.ReservedResources.MemoryMB != 0 {
		t.Fatalf("stopped credit: %#v %v", stopped, err)
	}
	status, err = m.ResourceStatus()
	if err != nil || status.Reserved != (ServiceLimit{}) || status.SitesReserved != 1 {
		t.Fatalf("stopped reservation: %#v %v", status, err)
	}
	m.hostBudget = allocation
	if _, err := m.Operate(req.Slug, "start"); err != nil {
		t.Fatal(err)
	}
	status, err = m.ResourceStatus()
	if err != nil || status.Reserved != allocation {
		t.Fatalf("restart reservation: %#v %v", status, err)
	}
}

func TestHybridRetainsOnlyInstalledDiskUntilPurge(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	m.quota, m.diskBudgetMB = &fakeQuota{}, 1024
	m.siteUID, m.siteGID = strconv.Itoa(os.Getuid()), strconv.Itoa(os.Getgid())
	req := validRequest(t)
	req.Resources.DiskMB = 1024
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	if _, err := m.Operate(req.Slug, "stop"); err != nil {
		t.Fatal(err)
	}
	status, err := m.ResourceStatus()
	if err != nil || status.DiskReservedMB != 1024 || status.DiskRemainingMB != 0 || status.SitesReserved != 1 {
		t.Fatalf("retained disk: %#v %v", status, err)
	}
	if err := m.Purge(req.Slug, req.Slug); err != nil {
		t.Fatal(err)
	}
	status, err = m.ResourceStatus()
	if err != nil || status.DiskReservedMB != 0 || status.SitesReserved != 0 {
		t.Fatalf("purged disk: %#v %v", status, err)
	}
}

func TestHybridProductionAndUncertainStopsRetainCapacity(t *testing.T) {
	for _, environment := range []string{"production", "staging"} {
		t.Run(environment, func(t *testing.T) {
			runner := &fakeRunner{}
			m := newTestManager(t, runner)
			req := validRequest(t)
			req.Environment = environment
			allocation := DefaultAllocation(environment)
			req.Resources = &allocation
			if _, err := m.Create(req); err != nil {
				t.Fatal(err)
			}
			m.jobs.Wait()
			if environment == "staging" {
				runner.err = errors.New("stop uncertain")
			}
			_, err := m.Operate(req.Slug, "stop")
			if (environment == "staging") != (err != nil) {
				t.Fatalf("stop: %v", err)
			}
			total, _ := allocation.total(environment)
			status, err := m.ResourceStatus()
			if err != nil || status.Reserved != total {
				t.Fatalf("reservation: %#v %v", status, err)
			}
		})
	}
}

type sidecarRunner struct{ *fakeRunner }

func (r sidecarRunner) Run(ctx context.Context, engine string, args, env []string, out io.Writer) error {
	if contains(args, "ps") {
		_, err := io.WriteString(out, `[{"Service":"wordpress","State":"exited"},{"Service":"mariadb","State":"exited"},{"Service":"editor","State":"running"}]`)
		return err
	}
	return r.fakeRunner.Run(ctx, engine, args, env, out)
}

func TestStopRetainsCapacityWhenSidecarRemains(t *testing.T) {
	m := newTestManager(t, sidecarRunner{&fakeRunner{}})
	root := resourcePlanFixture(t, m, "ready")
	if _, err := m.Operate(root.Slug, "stop"); !errors.Is(err, ErrConflict) {
		t.Fatalf("stop: %v", err)
	}
	status, err := m.ResourceStatus()
	total, _ := root.Resources.total("development")
	if err != nil || status.Reserved != total {
		t.Fatalf("sidecar reservation: %#v %v", status, err)
	}
}

func TestConcurrentRestartsCannotDoubleAdmit(t *testing.T) {
	runner := &fakeRunner{}
	m := newTestManager(t, runner)
	allocation := DefaultAllocation("staging")
	total, _ := allocation.total("staging")
	m.hostBudget, m.siteLimit = total, 2
	for _, slug := range []string{"first", "second"} {
		if err := os.Mkdir(filepath.Join(m.root, slug), 0700); err != nil {
			t.Fatal(err)
		}
		rec := record{Site: Site{Slug: slug, Environment: "staging", Status: "stopped", Resources: allocation}, Project: "aeris-" + slug + "-012345abcdef", ConfirmedStopped: true}
		if err := m.writeRecord(rec); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, slug := range []string{"first", "second"} {
		wg.Add(1)
		go func(i int, slug string) { defer wg.Done(); _, errs[i] = m.Operate(slug, "start") }(i, slug)
	}
	wg.Wait()
	if !((errs[0] == nil && errors.Is(errs[1], ErrConflict)) || (errs[1] == nil && errors.Is(errs[0], ErrConflict))) {
		t.Fatalf("restart admissions: %v", errs)
	}
}

func TestStoppedResizeUsesOnlyRetainedCreditAndUpdatesPlan(t *testing.T) {
	for _, environment := range []string{"development", "production"} {
		t.Run(environment, func(t *testing.T) {
			runner := &runtimeRunner{output: `[{"Service":"wordpress","State":"exited"},{"Service":"mariadb","State":"exited"}]`}
			m := newTestManager(t, runner)
			rec := resourcePlanFixture(t, m, "stopped")
			rec.Environment = environment
			rec.Resources = DefaultAllocation(environment)
			rec.ResourcePlan = defaultResourcePlan(environment, rec.Resources)
			rec.ConfirmedStopped = true
			if err := m.writeRecord(rec); err != nil {
				t.Fatal(err)
			}
			old, _ := rec.Resources.total(environment)
			m.hostBudget = old
			next := rec.Resources
			next.WordPress.MemoryMB++
			if _, err := m.UpdateResources(rec.Slug, next); !errors.Is(err, ErrConflict) {
				t.Fatalf("over budget resize: %v", err)
			}
			m.hostBudget.MemoryMB++
			site, err := m.UpdateResources(rec.Slug, next)
			if err != nil || site.ResourcePlan[environment] != next {
				t.Fatalf("resize: %#v %v", site, err)
			}
			want := int64(0)
			if environment == "production" {
				want = old.MemoryMB + 1
			}
			if site.ReservedResources == nil || site.ReservedResources.MemoryMB != want {
				t.Fatalf("credit: %#v", site.ReservedResources)
			}
		})
	}
}

func TestCapacityRejectionsDoNotChangeStoppedRecord(t *testing.T) {
	runner := &runtimeRunner{output: `[{"Service":"wordpress","State":"exited"},{"Service":"mariadb","State":"exited"}]`}
	m := newTestManager(t, runner)
	rec := resourcePlanFixture(t, m, "stopped")
	rec.ConfirmedStopped = false
	rec.ResourcePlan = defaultResourcePlan(rec.Environment, rec.Resources)
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	m.hostBudget, _ = rec.Resources.total(rec.Environment)
	before, err := os.ReadFile(filepath.Join(m.root, rec.Slug, "site.json"))
	if err != nil {
		t.Fatal(err)
	}
	next := rec.Resources
	next.WordPress.MemoryMB++
	if _, err := m.UpdateResources(rec.Slug, next); !errors.Is(err, ErrInsufficientResources) {
		t.Fatalf("resize admission: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(m.root, rec.Slug, "site.json"))
	if err != nil || string(before) != string(after) {
		t.Fatal("rejected resize modified the record")
	}
	rec.ConfirmedStopped = true
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	m.hostBudget.MemoryMB--
	before, _ = os.ReadFile(filepath.Join(m.root, rec.Slug, "site.json"))
	if _, err := m.Operate(rec.Slug, "start"); !errors.Is(err, ErrInsufficientResources) {
		t.Fatalf("start admission: %v", err)
	}
	after, err = os.ReadFile(filepath.Join(m.root, rec.Slug, "site.json"))
	if err != nil || string(before) != string(after) {
		t.Fatal("rejected start modified the record")
	}
}

func TestReservationPolicyChangeRequiresCapacityAndExpectedPolicy(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	root := resourcePlanFixture(t, m, "ready")
	root.ResourcePlan = defaultResourcePlan(root.Environment, root.Resources)
	if err := m.writeRecord(root); err != nil {
		t.Fatal(err)
	}

	m.hostBudget, _ = root.Resources.total(root.Environment)
	yes, no := true, false
	if _, err := m.UpdateResourcePlanWithPolicy(root.Slug, root.ResourcePlan, root.ResourcePlan, &no, &yes); !errors.Is(err, ErrConflict) {
		t.Fatalf("unfunded guarantee: %v", err)
	}
	m.hostBudget, _, _ = root.ResourcePlan.total()
	site, err := m.UpdateResourcePlanWithPolicy(root.Slug, root.ResourcePlan, root.ResourcePlan, &no, &yes)
	if err != nil || !site.ReserveAllEnvironments {
		t.Fatalf("guarantee: %#v %v", site, err)
	}
	if _, err := m.UpdateResourcePlanWithPolicy(root.Slug, root.ResourcePlan, root.ResourcePlan, &no, &no); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale policy: %v", err)
	}
}

func TestGuaranteedMemberReportsRootPlanAndRetainsStoppedCredit(t *testing.T) {
	runner := &fakeRunner{}
	m := newTestManager(t, runner)
	root := resourcePlanFixture(t, m, "ready")
	root.ResourcePlan = defaultResourcePlan(root.Environment, root.Resources)
	root.ReserveAllEnvironments = true
	if err := m.writeRecord(root); err != nil {
		t.Fatal(err)
	}
	child := record{Site: Site{Slug: "child", Environment: "staging", SourceSiteSlug: root.Slug, Status: "ready", Resources: root.ResourcePlan["staging"]}, Project: "aeris-child-012345abcdef"}
	if err := os.Mkdir(filepath.Join(m.root, child.Slug), 0700); err != nil {
		t.Fatal(err)
	}
	if err := m.writeRecord(child); err != nil {
		t.Fatal(err)
	}
	site, err := m.Operate(child.Slug, "stop")
	limit, _ := child.Resources.total("staging")
	if err != nil || !site.ReserveAllEnvironments || site.ResourcePlan["production"] != root.ResourcePlan["production"] ||
		site.ReservedResources == nil || site.ReservedResources.CPUMillis != limit.CPUMillis || site.ReservedResources.MemoryMB != limit.MemoryMB {
		t.Fatalf("guaranteed member: %#v %v", site, err)
	}
}
