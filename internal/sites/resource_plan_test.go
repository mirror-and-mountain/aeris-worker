package sites

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestSiteAdmissionFundsFutureEnvironmentsBeforeCreatingFiles(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	request := validRequest(t)
	request.ReserveAllEnvironments = true
	m.hostBudget, _ = request.Resources.total("development")
	if _, err := m.Create(request); !errors.Is(err, ErrConflict) {
		t.Fatalf("admitted only enough capacity for the first environment: %v", err)
	}
	if _, err := os.Stat(filepath.Join(m.root, request.Slug)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed admission left a site directory: %v", err)
	}
}

func TestFundedEnvironmentsConsumeNoSecondReservationOrSiteSlot(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	root := resourcePlanFixture(t, m, "ready")
	root.ResourcePlan = defaultResourcePlan(root.Environment, root.Resources)
	root.ReserveAllEnvironments = true
	if err := m.writeRecord(root); err != nil {
		t.Fatal(err)
	}
	total, _, err := root.ResourcePlan.total()
	if err != nil {
		t.Fatal(err)
	}
	m.hostBudget, m.siteLimit = total, 1
	for _, name := range []string{"staging", "production"} {
		m.mu.Lock()
		_, err := m.admitSiteResources(name, root.ResourcePlan[name], root.Slug, nil)
		m.mu.Unlock()
		if err != nil {
			t.Fatalf("reserved %s needed new capacity: %v", name, err)
		}
		member := record{Site: Site{Slug: "example-" + name, SourceSiteSlug: root.Slug, Environment: name,
			Resources: root.ResourcePlan[name], Status: "ready"}, Project: "aeris-example-" + name + "-012345abcdef"}
		if name == "staging" {
			member.Status = "stopped"
		}
		if err := os.Mkdir(filepath.Join(m.root, member.Slug), 0700); err != nil {
			t.Fatal(err)
		}
		if err := m.writeRecord(member); err != nil {
			t.Fatal(err)
		}
	}
	status, err := m.ResourceStatus()
	if err != nil || status.Reserved != total || status.Remaining != (ServiceLimit{}) || status.SitesReserved != 1 || status.SitesRemaining != 0 || status.EnvironmentsRegistered != 3 {
		t.Fatalf("the site reservation was counted repeatedly: %#v %v", status, err)
	}
	tooLarge := root.ResourcePlan["staging"]
	tooLarge.WordPress.MemoryMB++
	m.mu.Lock()
	_, err = m.admitSiteResources("staging", tooLarge, root.Slug, nil)
	m.mu.Unlock()
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("exceeded a reserved allowance: %v", err)
	}
}

func TestSiteCountCeilingBlocksNewRootsDespiteFreeResources(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	resourcePlanFixture(t, m, "stopped")
	m.siteLimit = 1
	request := validRequest(t)
	request.Slug = "another-site"
	if _, err := m.Create(request); !errors.Is(err, ErrConflict) {
		t.Fatalf("ignored the stopped site's slot: %v", err)
	}
}

func TestLegacySitesAdoptHybridPlanAndFencePlanEdits(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	root := resourcePlanFixture(t, m, "ready")
	environment := root.Environment
	if environment == "" {
		environment = "development"
	}
	plan := defaultResourcePlan(environment, root.Resources)
	initial, err := m.ResourceStatus()
	if err != nil || initial.LegacySites != 1 {
		t.Fatalf("legacy reservation was silently changed: %#v %v", initial, err)
	}
	m.hostBudget = initial.Reserved
	updated, err := m.UpdateResourcePlan(root.Slug, nil, plan)
	if err != nil || updated.Status != root.Status || updated.Resources != root.Resources || !reflect.DeepEqual(updated.ResourcePlan, plan) {
		t.Fatalf("plan adoption changed the running environment: %#v %v", updated, err)
	}
	status, err := m.ResourceStatus()
	if err != nil || status.LegacySites != 0 || status.Reserved != initial.Reserved {
		t.Fatalf("adopted reservation not accounted for: %#v %v", status, err)
	}
	if _, err := m.UpdateResourcePlan(root.Slug, nil, plan); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale plan edit was not fenced: %v", err)
	}
}

func TestResourcePlansRejectMissingEnvironmentsAndUnfundedRunningLimits(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	root := resourcePlanFixture(t, m, "ready")
	environment := root.Environment
	if environment == "" {
		environment = "development"
	}

	plan := defaultResourcePlan(environment, root.Resources)
	delete(plan, "production")
	if _, err := m.UpdateResourcePlan(root.Slug, nil, plan); !errors.Is(err, ErrInvalid) {
		t.Fatalf("accepted an incomplete plan: %v", err)
	}
	plan = defaultResourcePlan(environment, root.Resources)
	allocation := plan[environment]
	allocation.WordPress.MemoryMB--
	plan[environment] = allocation
	if _, err := m.UpdateResourcePlan(root.Slug, nil, plan); !errors.Is(err, ErrConflict) {
		t.Fatalf("lowered the reservation below the running limits: %v", err)
	}
}

func resourcePlanFixture(t *testing.T, m *Manager, state string) record {
	t.Helper()
	root := runtimeFixture(t, m, state)
	root.Environment = "development"
	root.Resources = DefaultAllocation("development")
	if err := m.writeRecord(root); err != nil {
		t.Fatal(err)
	}
	return root
}
