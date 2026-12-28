package sites

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestResourceHoldReservesSubsetAndIsConsumedWithoutDoubleCharging(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	req := validRequest(t)
	production := DefaultAllocation("production")
	devTotal, _ := req.Resources.total("development")
	prodTotal, _ := production.total("production")
	m.hostBudget = ServiceLimit{devTotal.CPUMillis + prodTotal.CPUMillis, devTotal.MemoryMB + prodTotal.MemoryMB}
	request := ResourceHoldRequest{ID: "0123456789abcdef0123456789abcdef", RootSlug: req.Slug,
		ExpiresInSeconds: 1800, Environments: map[string]HeldEnvironment{
			"development": {Slug: req.Slug, Resources: *req.Resources},
			"production":  {Slug: "example-production", Resources: production},
		}}
	hold, err := m.CreateResourceHold(request)
	if err != nil {
		t.Fatal(err)
	}
	if retry, err := m.CreateResourceHold(request); err != nil || !retry.ExpiresAt.Equal(hold.ExpiresAt) {
		t.Fatalf("idempotent retry extended checkout hold: %#v %v", retry, err)
	}
	status, err := m.ResourceStatus()
	if err != nil || status.Remaining != (ServiceLimit{}) || status.HeldCapacity.CPUMillis != m.hostBudget.CPUMillis {
		t.Fatalf("plan was not reserved: %#v %v", status, err)
	}
	other := req
	other.Slug, other.AutoPort, other.Port = "unheld-site", true, 0
	if _, err := m.Create(other); !errors.Is(err, ErrInsufficientResources) {
		t.Fatalf("unheld site stole checkout capacity: %v", err)
	}
	req.ResourceHoldID = hold.ID
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	status, err = m.ResourceStatus()
	if err != nil || status.Remaining != (ServiceLimit{}) || status.HeldCapacity.CPUMillis != prodTotal.CPUMillis {
		t.Fatalf("installed environment double charged: %#v %v", status, err)
	}
	rec, err := m.readRecord(req.Slug)
	if err != nil {
		t.Fatal(err)
	}
	rec.Status, rec.ConfirmedStopped = "stopped", true
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	status, err = m.ResourceStatus()
	if err != nil || status.Reserved != m.hostBudget {
		t.Fatalf("stopping an installed environment lost its checkout commitment: %#v %v", status, err)
	}
	m.mu.Lock()
	err = m.admitStartLocked(rec)
	m.mu.Unlock()
	if err != nil {
		t.Fatalf("held environment could not reclaim its own startup capacity: %v", err)
	}
	if _, err := m.UpdateResources(req.Slug, production); !errors.Is(err, ErrConflict) {
		t.Fatalf("active checkout allocation was resized: %v", err)
	}
	rec.Status, rec.ConfirmedStopped = "ready", false
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	child := req
	child.Slug, child.SourceSiteSlug, child.Environment, child.Resources = "example-production", req.Slug, "production", &production
	child.ThemeSlug, child.AutoPort, child.Port = req.Slug, true, 0
	child.Source = "site"
	theme := filepath.Join(m.root, req.Slug, "files", "public", "wp-content", "themes", req.Slug)
	if err := os.MkdirAll(theme, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(theme, "style.css"), []byte("/* Theme Name: Held plan fixture */"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create(child); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	if err := m.ReleaseResourceHold(hold.ID); err != nil {
		t.Fatal(err)
	}
	status, err = m.ResourceStatus()
	if err != nil || status.HeldCapacity != (ReservationCredit{}) || status.Reserved != m.hostBudget {
		t.Fatalf("release removed installed reservations: %#v %v", status, err)
	}
}

func TestResourceHoldCannotBeStolenOrMismatchedAndExpires(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	req := validRequest(t)
	production := DefaultAllocation("production")
	req.Environment, req.Resources = "production", &production
	hold, err := m.CreateResourceHold(ResourceHoldRequest{ID: "1123456789abcdef0123456789abcdef", RootSlug: req.Slug,
		Environments: map[string]HeldEnvironment{"production": {Slug: req.Slug, Resources: *req.Resources}}})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := m.Create(req); !errors.Is(err, ErrConflict) {
		t.Fatalf("unheld create stole reserved slug: %v", err)
	}
	req.ResourceHoldID = hold.ID
	mismatch := req
	mismatch.Environment = "staging"
	if _, err := m.Create(mismatch); !errors.Is(err, ErrConflict) {
		t.Fatalf("excluded environment accepted: %v", err)
	}
	hold.ExpiresAt = time.Now().Add(-time.Minute)
	data, err := json.Marshal(hold)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.resourceHoldPath(hold.ID), data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create(req); !errors.Is(err, ErrConflict) {
		t.Fatalf("expired hold was consumed: %v", err)
	}
	status, err := m.ResourceStatus()
	if err != nil || status.HeldCapacity != (ReservationCredit{}) {
		t.Fatalf("expired capacity remained reserved: %#v %v", status, err)
	}
	if err := m.ReleaseResourceHold(hold.ID); err != nil {
		t.Fatalf("release retry was not idempotent: %v", err)
	}
}

func TestResourceHoldRenewalIsBoundedAndRetrySafe(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	allocation := DefaultAllocation("production")
	hold, err := m.CreateResourceHold(ResourceHoldRequest{ID: "9123456789abcdef0123456789abcdef", RootSlug: "reserved",
		ExpiresInSeconds: 60, Environments: map[string]HeldEnvironment{"production": {Slug: "reserved", Resources: allocation}}})
	if err != nil {
		t.Fatal(err)
	}
	renewal := ResourceHoldRenewal{ExpectedExpiresAt: hold.ExpiresAt, ExpiresAt: hold.ExpiresAt.Add(30 * time.Minute)}
	renewed, err := m.RenewResourceHold(hold.ID, renewal)
	if err != nil || !renewed.ExpiresAt.Equal(renewal.ExpiresAt) {
		t.Fatalf("renewal failed: %#v %v", renewed, err)
	}
	retry, err := m.RenewResourceHold(hold.ID, renewal)
	if err != nil || !retry.ExpiresAt.Equal(renewed.ExpiresAt) {
		t.Fatalf("retry changed expiry: %#v %v", retry, err)
	}
	if _, err := m.RenewResourceHold(hold.ID, ResourceHoldRenewal{ExpiresAt: renewed.ExpiresAt}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("renewal without the observed expiry was accepted: %v", err)
	}
	if _, err := m.RenewResourceHold(hold.ID, ResourceHoldRenewal{
		ExpectedExpiresAt: hold.ExpiresAt, ExpiresAt: renewal.ExpiresAt.Add(time.Minute),
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale renewal was accepted: %v", err)
	}
	for _, expiry := range []time.Time{renewed.ExpiresAt, renewed.ExpiresAt.Add(-time.Minute), time.Now().Add(2 * time.Hour)} {
		if _, err := m.RenewResourceHold(hold.ID, ResourceHoldRenewal{
			ExpectedExpiresAt: renewed.ExpiresAt, ExpiresAt: expiry,
		}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid expiry %s accepted: %v", expiry, err)
		}
	}
	renewed.ExpiresAt = time.Now().Add(-time.Minute)
	data, err := json.Marshal(renewed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.resourceHoldPath(hold.ID), data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.RenewResourceHold(hold.ID, ResourceHoldRenewal{
		ExpectedExpiresAt: renewed.ExpiresAt, ExpiresAt: time.Now().Add(30 * time.Minute),
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expired hold was renewed: %v", err)
	}
}

func TestConcurrentResourceHoldRenewalsCannotOverwriteEachOther(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	allocation := DefaultAllocation("production")
	hold, err := m.CreateResourceHold(ResourceHoldRequest{ID: "8123456789abcdef0123456789abcdef", RootSlug: "reserved",
		ExpiresInSeconds: 60, Environments: map[string]HeldEnvironment{"production": {Slug: "reserved", Resources: allocation}}})
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for _, extension := range []time.Duration{20 * time.Minute, 30 * time.Minute} {
		go func(extension time.Duration) {
			_, err := m.RenewResourceHold(hold.ID, ResourceHoldRenewal{
				ExpectedExpiresAt: hold.ExpiresAt, ExpiresAt: hold.ExpiresAt.Add(extension),
			})
			results <- err
		}(extension)
	}
	successes, conflicts := 0, 0
	for range 2 {
		switch err := <-results; {
		case err == nil:
			successes++
		case errors.Is(err, ErrConflict):
			conflicts++
		default:
			t.Fatalf("unexpected renewal result: %v", err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("renewals succeeded %d times and conflicted %d times", successes, conflicts)
	}
}

func TestEnvironmentLimitCountsInstalledAndHeldEnvironmentsOnce(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	m.maxEnvironments = 2
	req := validRequest(t)
	production := DefaultAllocation("production")
	hold, err := m.CreateResourceHold(ResourceHoldRequest{ID: "2123456789abcdef0123456789abcdef", RootSlug: req.Slug,
		Environments: map[string]HeldEnvironment{
			"development": {Slug: req.Slug, Resources: *req.Resources},
			"production":  {Slug: "example-production", Resources: production},
		}})
	if err != nil {
		t.Fatal(err)
	}

	status, err := m.ResourceStatus()
	if err != nil || !status.EnvironmentLimitSupported || status.MaxEnvironments != 2 || status.EnvironmentSlotsUsed != 2 {
		t.Fatalf("held environments not counted: %#v %v", status, err)
	}
	other := req
	other.Slug, other.AutoPort, other.Port = "other", true, 0
	if _, err := m.Create(other); !errors.Is(err, ErrEnvironmentLimit) {
		t.Fatalf("unheld environment bypassed count limit: %v", err)
	}
	req.ResourceHoldID = hold.ID
	if _, err := m.Create(req); err != nil {
		t.Fatalf("held environment was rejected: %v", err)
	}
	m.jobs.Wait()
	status, err = m.ResourceStatus()
	if err != nil || status.EnvironmentsRegistered != 1 || status.EnvironmentSlotsUsed != 2 {
		t.Fatalf("consumed hold was double counted: %#v %v", status, err)
	}
	if err := m.ReleaseResourceHold(hold.ID); err != nil {
		t.Fatal(err)
	}
	status, err = m.ResourceStatus()
	if err != nil || status.EnvironmentSlotsUsed != 1 {
		t.Fatalf("unconsumed held slot was not released: %#v %v", status, err)
	}
	if _, err := m.Create(other); err != nil {
		t.Fatalf("released slot could not be reused: %v", err)
	}
	m.jobs.Wait()
	if _, err := m.CreateResourceHold(ResourceHoldRequest{ID: "3123456789abcdef0123456789abcdef", RootSlug: "third",
		Environments: map[string]HeldEnvironment{"production": {Slug: "third", Resources: production}}}); !errors.Is(err, ErrEnvironmentLimit) {
		t.Fatalf("new hold bypassed count limit: %v", err)
	}
}

func TestConcurrentResourceHoldsCannotExceedEnvironmentLimit(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	m.maxEnvironments = 1
	allocation := DefaultAllocation("production")
	requests := []ResourceHoldRequest{
		{ID: "4123456789abcdef0123456789abcdef", RootSlug: "first",
			Environments: map[string]HeldEnvironment{"production": {Slug: "first", Resources: allocation}}},
		{ID: "5123456789abcdef0123456789abcdef", RootSlug: "second",
			Environments: map[string]HeldEnvironment{"production": {Slug: "second", Resources: allocation}}},
	}

	results := make(chan error, len(requests))
	for _, request := range requests {
		go func(req ResourceHoldRequest) {
			_, err := m.CreateResourceHold(req)
			results <- err
		}(request)
	}
	accepted, rejected := 0, 0
	for range requests {
		err := <-results
		switch {
		case err == nil:
			accepted++
		case errors.Is(err, ErrEnvironmentLimit):
			rejected++
		default:
			t.Fatalf("unexpected hold result: %v", err)
		}
	}
	if accepted != 1 || rejected != 1 {
		t.Fatalf("limit admitted %d holds and rejected %d", accepted, rejected)
	}
}

func TestEnvironmentTypeLimitCountsHoldsAndInstalledOnce(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	m.environmentTypeLimits = EnvironmentTypeLimits{"development": 1}
	req := validRequest(t)
	hold, err := m.CreateResourceHold(ResourceHoldRequest{ID: "6123456789abcdef0123456789abcdef", RootSlug: req.Slug,
		Environments: map[string]HeldEnvironment{"development": {Slug: req.Slug, Resources: *req.Resources}}})
	if err != nil {
		t.Fatal(err)
	}

	other := req
	other.Slug, other.AutoPort, other.Port = "other", true, 0
	if _, err := m.Create(other); !errors.Is(err, ErrEnvironmentLimit) {
		t.Fatalf("direct create bypassed type limit: %v", err)
	}
	req.ResourceHoldID = hold.ID
	if _, err := m.Create(req); err != nil {
		t.Fatalf("held environment was rejected: %v", err)
	}
	m.jobs.Wait()
	status, err := m.ResourceStatus()
	if err != nil || !status.EnvironmentTypeLimitsSupported || status.EnvironmentTypeSlotsUsed["development"] != 1 {
		t.Fatalf("consumed hold was double counted: %#v %v", status, err)
	}
	if _, err := m.CreateResourceHold(ResourceHoldRequest{ID: "7123456789abcdef0123456789abcdef", RootSlug: "other",
		Environments: map[string]HeldEnvironment{"development": {Slug: "other", Resources: *other.Resources}}}); !errors.Is(err, ErrEnvironmentLimit) {
		t.Fatalf("hold bypassed type limit: %v", err)
	}
	production := DefaultAllocation("production")
	if _, err := m.CreateResourceHold(ResourceHoldRequest{ID: "8123456789abcdef0123456789abcdef", RootSlug: "production",
		Environments: map[string]HeldEnvironment{"production": {Slug: "production", Resources: production}}}); err != nil {
		t.Fatalf("unlimited production type was rejected: %v", err)
	}
}

func TestConcurrentResourceHoldsCannotExceedTypeLimit(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	m.environmentTypeLimits = EnvironmentTypeLimits{"production": 1}
	allocation := DefaultAllocation("production")
	requests := []ResourceHoldRequest{
		{ID: "9123456789abcdef0123456789abcdef", RootSlug: "first",
			Environments: map[string]HeldEnvironment{"production": {Slug: "first", Resources: allocation}}},
		{ID: "a123456789abcdef0123456789abcdef", RootSlug: "second",
			Environments: map[string]HeldEnvironment{"production": {Slug: "second", Resources: allocation}}},
	}
	results := make(chan error, len(requests))
	for _, request := range requests {
		go func(req ResourceHoldRequest) {
			_, err := m.CreateResourceHold(req)
			results <- err
		}(request)
	}
	accepted, rejected := 0, 0
	for range requests {
		switch err := <-results; {
		case err == nil:
			accepted++
		case errors.Is(err, ErrEnvironmentLimit):
			rejected++
		default:
			t.Fatalf("unexpected hold result: %v", err)
		}
	}
	if accepted != 1 || rejected != 1 {
		t.Fatalf("type limit admitted %d holds and rejected %d", accepted, rejected)
	}
}

func TestEnvironmentTypeLimitRejectsNewRestore(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	m.environmentTypeLimits = EnvironmentTypeLimits{"production": 1}
	allocation := DefaultAllocation("production")
	_, err := m.CreateResourceHold(ResourceHoldRequest{ID: "b123456789abcdef0123456789abcdef", RootSlug: "reserved",
		Environments: map[string]HeldEnvironment{"production": {Slug: "reserved", Resources: allocation}}})
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	_, err = m.reserveRestoreSite("restore", RestoreCreate{Application: "meros", ThemeSlug: "theme", Environment: "production",
		Title: "Restore", Resources: &allocation}, nil)
	m.mu.Unlock()
	if !errors.Is(err, ErrEnvironmentLimit) {
		t.Fatalf("restore bypassed type limit: %v", err)
	}
}

func TestRestoreCannotClaimSlugReservedByCapacityHold(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	allocation := DefaultAllocation("production")
	_, err := m.CreateResourceHold(ResourceHoldRequest{ID: "a123456789abcdef0123456789abcdef", RootSlug: "reserved",
		Environments: map[string]HeldEnvironment{"production": {Slug: "reserved", Resources: allocation}}})
	if err != nil {
		t.Fatal(err)
	}
	create := RestoreCreate{Application: "meros", ThemeSlug: "theme", Environment: "production", Title: "Restore", Resources: &allocation}
	m.mu.Lock()
	_, err = m.reserveRestoreSite("reserved", create, nil)
	m.mu.Unlock()
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("restore claimed a held slug: %v", err)
	}
	m.mu.Lock()
	_, err = m.reserveRestoreSite("another", create, nil)
	m.mu.Unlock()
	if err != nil {
		t.Fatalf("unrelated restore was rejected: %v", err)
	}
}

func TestRestoreConsumesOnlyItsMatchingCapacityHold(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	allocation := DefaultAllocation("production")
	total, err := allocation.total("production")
	if err != nil {
		t.Fatal(err)
	}
	m.hostBudget = total
	m.maxEnvironments = 1
	m.hostingSizePolicy = HostingSizePolicy{"production": {
		"basic": {MaxEnvironments: 1, Resources: allocation},
	}}
	hold, err := m.CreateResourceHold(ResourceHoldRequest{ID: "f123456789abcdef0123456789abcdef", RootSlug: "restore",
		Environments: map[string]HeldEnvironment{"production": {Slug: "restore", SizeID: "basic", Resources: allocation}}})
	if err != nil {
		t.Fatal(err)
	}
	create := RestoreCreate{Application: "meros", ThemeSlug: "theme", Environment: "production", Title: "Restore",
		SizeID: "other", ResourceHoldID: hold.ID, Resources: &allocation}
	m.mu.Lock()
	_, err = m.reserveRestoreSite("restore", create, nil)
	m.mu.Unlock()
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("restore accepted a mismatched held size: %v", err)
	}
	create.SizeID = "basic"
	m.mu.Lock()
	_, err = m.reserveRestoreSite("different", create, nil)
	m.mu.Unlock()
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("restore accepted a mismatched held slug: %v", err)
	}
	m.mu.Lock()
	rec, err := m.reserveRestoreSite("restore", create, nil)
	m.mu.Unlock()
	if err != nil {
		t.Fatalf("matching held restore was rejected: %v", err)
	}
	if rec.ResourceHoldID != hold.ID {
		t.Fatal("restore did not persist its hold identity")
	}
	status, err := m.ResourceStatus()
	if err != nil || status.EnvironmentSlotsUsed != 1 || status.Remaining != (ServiceLimit{}) || status.HeldCapacity != (ReservationCredit{}) {
		t.Fatalf("held restore was double-counted: %#v %v", status, err)
	}
	if err := m.ReleaseResourceHold(hold.ID); err != nil {
		t.Fatal(err)
	}
	status, err = m.ResourceStatus()
	if err != nil || status.EnvironmentSlotsUsed != 1 || status.Reserved != total {
		t.Fatalf("releasing the hold removed restored capacity: %#v %v", status, err)
	}
}

func TestRestoreRejectsExpiredCapacityHold(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	allocation := DefaultAllocation("production")
	hold, err := m.CreateResourceHold(ResourceHoldRequest{ID: "e123456789abcdef0123456789abcdef", RootSlug: "restore",
		Environments: map[string]HeldEnvironment{"production": {Slug: "restore", Resources: allocation}}})
	if err != nil {
		t.Fatal(err)
	}
	hold.ExpiresAt = time.Now().Add(-time.Minute)
	data, err := json.Marshal(hold)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.resourceHoldPath(hold.ID), data, 0600); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	_, err = m.reserveRestoreSite("restore", RestoreCreate{Application: "meros", ThemeSlug: "theme", Environment: "production",
		Title: "Restore", ResourceHoldID: hold.ID, Resources: &allocation}, nil)
	m.mu.Unlock()
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("restore accepted an expired hold: %v", err)
	}
}

func TestHeldHostingSizeIdentityIsBoundAndPersisted(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	req := validRequest(t)
	request := ResourceHoldRequest{ID: "c123456789abcdef0123456789abcdef", RootSlug: req.Slug,
		Environments: map[string]HeldEnvironment{"development": {Slug: req.Slug, SizeID: "basic", Resources: *req.Resources}}}
	hold, err := m.CreateResourceHold(request)
	if err != nil {
		t.Fatal(err)
	}

	req.ResourceHoldID, req.SizeID = hold.ID, "standard"
	if _, err := m.Create(req); !errors.Is(err, ErrConflict) {
		t.Fatalf("hold accepted a different hosting size: %v", err)
	}
	req.SizeID = ""
	if _, err := m.Create(req); !errors.Is(err, ErrConflict) {
		t.Fatalf("hold accepted a missing hosting size: %v", err)
	}
	req.SizeID = "basic"
	site, err := m.Create(req)
	if err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	rec, err := m.readRecord(req.Slug)
	if err != nil || site.SizeID != "basic" || rec.SizeID != "basic" {
		t.Fatalf("hosting size was not persisted: %#v %#v %v", site, rec, err)
	}
	if _, err := m.ResourceStatus(); err != nil {
		t.Fatalf("matching installed hold was rejected: %v", err)
	}
	changed := request.Environments["development"]
	changed.SizeID = "other"
	request.Environments["development"] = changed
	if _, err := m.CreateResourceHold(request); !errors.Is(err, ErrConflict) {
		t.Fatalf("idempotent hold accepted a different hosting size: %v", err)
	}
	rec.SizeID = "standard"
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ResourceStatus(); err == nil {
		t.Fatal("capacity status accepted a held environment with a different hosting size")
	}
}

func TestRestorePersistsHostingSizeIdentity(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	allocation := DefaultAllocation("production")
	create := RestoreCreate{Application: "meros", ThemeSlug: "theme", Environment: "production",
		SizeID: "basic", Title: "Restore", Resources: &allocation}
	m.mu.Lock()
	rec, err := m.reserveRestoreSite("restore", create, nil)
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := m.readRecord("restore")
	if err != nil || rec.SizeID != "basic" || persisted.SizeID != "basic" {
		t.Fatalf("restore size identity: %#v %#v %v", rec, persisted, err)
	}
	create.SizeID = "invalid size"
	m.mu.Lock()
	_, err = m.reserveRestoreSite("other", create, nil)
	m.mu.Unlock()
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("restore accepted invalid hosting size identity: %v", err)
	}
}

func TestHostingSizePolicyCountsHoldsAndInstalledEnvironments(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	req := validRequest(t)
	m.hostingSizePolicy = HostingSizePolicy{"development": {
		"basic":    {MaxEnvironments: 1, Resources: *req.Resources},
		"standard": {MaxEnvironments: 1, Resources: *req.Resources},
	}}
	first := ResourceHoldRequest{ID: "d123456789abcdef0123456789abcdef", RootSlug: req.Slug,
		Environments: map[string]HeldEnvironment{"development": {Slug: req.Slug, SizeID: "basic", Resources: *req.Resources}}}
	hold, err := m.CreateResourceHold(first)
	if err != nil {
		t.Fatal(err)
	}
	other := ResourceHoldRequest{ID: "e123456789abcdef0123456789abcdef", RootSlug: "other",
		Environments: map[string]HeldEnvironment{"development": {Slug: "other", SizeID: "basic", Resources: *req.Resources}}}
	if _, err := m.CreateResourceHold(other); !errors.Is(err, ErrEnvironmentLimit) {
		t.Fatalf("second basic hold bypassed limit: %v", err)
	}
	other.Environments["development"] = HeldEnvironment{Slug: "other", SizeID: "standard", Resources: *req.Resources}
	if _, err := m.CreateResourceHold(other); err != nil {
		t.Fatalf("same allocation under another size ID rejected: %v", err)
	}
	req.ResourceHoldID, req.SizeID = hold.ID, "basic"
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	status, err := m.ResourceStatus()
	if err != nil || status.HostingSizeSlotsUsed["development"]["basic"] != 1 ||
		status.HostingSizeSlotsUsed["development"]["standard"] != 1 {
		t.Fatalf("held and installed counts: %#v %v", status.HostingSizeSlotsUsed, err)
	}
}

func TestHostingSizePolicyRejectsUnclassifiedAndMismatchedRequests(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	req := validRequest(t)
	m.hostingSizePolicy = HostingSizePolicy{"development": {
		"basic": {MaxEnvironments: 1, Resources: *req.Resources},
	}}
	for _, id := range []string{"", "unknown"} {
		req.SizeID = id
		if _, err := m.Create(req); !errors.Is(err, ErrConflict) {
			t.Fatalf("accepted unclassified size %q: %v", id, err)
		}
	}
	mismatch := *req.Resources
	mismatch.App.MemoryMB++
	req.SizeID, req.Resources = "basic", &mismatch
	if _, err := m.Create(req); !errors.Is(err, ErrConflict) {
		t.Fatalf("accepted mismatched size allocation: %v", err)
	}
	allocation := DefaultAllocation("development")
	m.mu.Lock()
	_, err := m.reserveRestoreSite("restore", RestoreCreate{Application: "meros", ThemeSlug: "theme", Environment: "development",
		Title: "Restore", Resources: &allocation}, nil)
	m.mu.Unlock()
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("restore accepted a missing hosting size: %v", err)
	}
}

func TestHostingSizePolicyRejectsExistingUnclassifiedEnvironments(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	req := validRequest(t)
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	m.hostingSizePolicy = HostingSizePolicy{"development": {
		"basic": {MaxEnvironments: 1, Resources: *req.Resources},
	}}
	if _, err := m.ResourceStatus(); !errors.Is(err, ErrConflict) {
		t.Fatalf("accepted unclassified existing environment: %v", err)
	}
}
