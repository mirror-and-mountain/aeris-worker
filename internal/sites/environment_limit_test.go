package sites

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestEnvironmentLimitPersistsAndBlocksBothRootsAndChildren(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	root := resourcePlanFixture(t, m, "stopped")
	root.ResourcePlan = defaultResourcePlan("development", root.Resources)
	root.ReserveAllEnvironments = true
	if err := m.writeRecord(root); err != nil {
		t.Fatal(err)
	}
	limit := int64(1)
	if err := m.SetEnvironmentLimit(&limit); err != nil {
		t.Fatal(err)
	}
	loaded, err := readEnvironmentLimit(m.root)
	if err != nil || loaded == nil || *loaded != 1 {
		t.Fatalf("limit not persisted: %v %v", loaded, err)
	}
	status, err := m.ResourceStatus()
	if err != nil || status.EnvironmentsRegistered != 1 || status.EnvironmentsRemaining == nil || *status.EnvironmentsRemaining != 0 {
		t.Fatalf("incorrect limit status: %#v %v", status, err)
	}
	m.mu.Lock()
	_, childErr := m.admitSiteResources("staging", root.ResourcePlan["staging"], root.Slug, nil)
	_, rootErr := m.admitSiteResources("development", root.Resources, "", root.ResourcePlan)
	m.mu.Unlock()
	if !errors.Is(childErr, ErrConflict) || !errors.Is(rootErr, ErrConflict) {
		t.Fatalf("ceiling did not block both admissions: %v %v", childErr, rootErr)
	}
	if err := m.SetEnvironmentLimit(nil); err != nil {
		t.Fatal(err)
	}
	loaded, err = readEnvironmentLimit(m.root)
	if err != nil || loaded != nil {
		t.Fatalf("cleared limit not persisted: %v %v", loaded, err)
	}
}

func TestEnvironmentLimitRejectsCorruptRecordsAndInvalidValues(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	for _, invalid := range []int64{0, -1, 100001} {
		if err := m.SetEnvironmentLimit(&invalid); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted limit %d: %v", invalid, err)
		}
	}
	path := filepath.Join(m.root, ".environment-limit.json")
	if err := os.WriteFile(path, []byte(`{"limit":0}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readEnvironmentLimit(m.root); err == nil {
		t.Fatal("corrupt limit must fail closed")
	}
}

func TestEnvironmentLimitSerializesConcurrentProvisioning(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	limit := int64(1)
	if err := m.SetEnvironmentLimit(&limit); err != nil {
		t.Fatal(err)
	}
	first := validRequest(t)
	second := validRequest(t)
	first.Slug, second.Slug = "first-site", "second-site"
	results := make(chan error, 2)
	start := make(chan struct{})
	for _, request := range []Request{first, second} {
		go func() {
			<-start
			_, err := m.Create(request)
			results <- err
		}()
	}
	close(start)
	succeeded, blocked := 0, 0
	for range 2 {
		err := <-results
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, ErrConflict):
			blocked++
		default:
			t.Fatalf("unexpected provisioning result: %v", err)
		}
	}
	if succeeded != 1 || blocked != 1 {
		t.Fatalf("got %d accepted and %d blocked requests", succeeded, blocked)
	}
	m.jobs.Wait()
	status, err := m.ResourceStatus()
	if err != nil || status.EnvironmentsRegistered != 1 {
		t.Fatalf("unexpected registered environments: %#v %v", status, err)
	}
}
