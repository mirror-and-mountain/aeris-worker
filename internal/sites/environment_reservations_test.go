package sites

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func environmentReservationFixture(t *testing.T, m *Manager, state string) record {
	t.Helper()
	root := runtimeFixture(t, m, state)
	root.Environment = "development"
	root.Resources = DefaultAllocation("development")
	if err := m.writeRecord(root); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestObsoleteSiteAndEnvironmentLimitsDoNotBlockStartupOrAdmission(t *testing.T) {
	t.Setenv("AERIS_HOST_MAX_SITES", "invalid")
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".environment-limit.json"), []byte(`{"limit":0}`), 0600); err != nil {
		t.Fatal(err)
	}
	templates := t.TempDir()
	for _, file := range []string{"compose.yaml", "compose.setup.yaml", "compose.dev.yaml", "Dockerfile", "setup.sh", "deny-git.conf"} {
		if err := os.WriteFile(filepath.Join(templates, file), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	m, err := newManager(context.Background(), root, templates, "podman", &fakeRunner{})
	if err != nil {
		t.Fatalf("obsolete limits affected startup: %v", err)
	}
	defer m.Close()
	m.hostBudget = ServiceLimit{CPUMillis: 1000000, MemoryMB: 1000000}
	rec := environmentReservationFixture(t, m, "ready")
	m.mu.Lock()
	err = m.admitEnvironmentResources("staging", "", DefaultAllocation("staging"))
	m.mu.Unlock()
	if err != nil {
		t.Fatalf("child blocked despite capacity for %s: %v", rec.Slug, err)
	}
}

func TestEnvironmentAdmissionChargesOnlyInstalledAllocations(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	root := environmentReservationFixture(t, m, "ready")
	rootTotal, _ := root.Resources.total("development")
	child := DefaultAllocation("staging")
	childTotal, _ := child.total("staging")
	m.hostBudget = rootTotal
	m.mu.Lock()
	err := m.admitEnvironmentResources("staging", "", child)
	m.mu.Unlock()
	if !errors.Is(err, ErrInsufficientResources) {
		t.Fatalf("child admitted without capacity: %v", err)
	}

	m.hostBudget.CPUMillis += childTotal.CPUMillis
	m.hostBudget.MemoryMB += childTotal.MemoryMB
	m.mu.Lock()
	err = m.admitEnvironmentResources("staging", "", child)
	m.mu.Unlock()
	if err != nil {
		t.Fatalf("child rejected despite capacity: %v", err)
	}
	status, err := m.ResourceStatus()
	if err != nil || !status.EnvironmentReservations || status.Reserved != rootTotal {
		t.Fatalf("uncreated environments charged: %#v %v", status, err)
	}
}

func TestIndependentSitesUseOnlyEnvironmentCapacity(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	request := validRequest(t)
	total, _ := request.Resources.total("development")
	m.hostBudget = ServiceLimit{CPUMillis: 2 * total.CPUMillis, MemoryMB: 2 * total.MemoryMB}
	for _, slug := range []string{"first", "second"} {
		request.Slug, request.AutoPort, request.Port = slug, true, 0
		created, err := m.Create(request)
		if err != nil || created.ReservedResources == nil || created.ReservedResources.CPUMillis != total.CPUMillis || created.ReservedResources.MemoryMB != total.MemoryMB {
			t.Fatalf("create %s: %#v %v", slug, created, err)
		}
		m.jobs.Wait()
	}
	status, err := m.ResourceStatus()
	if err != nil || status.Reserved != m.hostBudget || status.EnvironmentsRegistered != 2 {
		t.Fatalf("incorrect independent reservations: %#v %v", status, err)
	}
	request.Slug = "third"
	if _, err := m.Create(request); !errors.Is(err, ErrInsufficientResources) {
		t.Fatalf("created environment without capacity: %v", err)
	}
}
