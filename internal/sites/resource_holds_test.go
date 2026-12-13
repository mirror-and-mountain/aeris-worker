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
	child.ThemeSource = "site"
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
