package sites

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestInspectRunningManagedSitesRefusesActiveWorkerWithoutEngineCalls(t *testing.T) {
	root, err := os.MkdirTemp(".", ".lifecycle-inspect-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(filepath.Join(root, ".worker.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	if running, err := WorkerIsRunning(root); err != nil || !running {
		t.Fatalf("WorkerIsRunning() = %t, %v; want true", running, err)
	}
	_, err = InspectRunningManagedSites(context.Background(), root, "unused", "docker")
	if err == nil || !strings.Contains(err.Error(), "worker is running") {
		t.Fatalf("InspectRunningManagedSites() error = %v, want active-worker refusal", err)
	}
}

func TestMaintenanceLockPreventsWorkerRestartDuringManagedCheck(t *testing.T) {
	root, err := os.MkdirTemp(".", ".maintenance-lock-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := AcquireWorkerDataLock(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireWorkerDataLock(root); err == nil {
		t.Fatal("second worker acquired maintenance lock")
	}
	sites, err := InspectRunningManagedSitesLocked(context.Background(), root, "unused", "docker", lock)
	if err != nil || len(sites) != 0 {
		t.Fatalf("locked inspection = %v, %v", sites, err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := AcquireWorkerDataLock(root)
	if err != nil {
		t.Fatalf("worker could not acquire released maintenance lock: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestManagerTakesOwnershipOfMaintenanceLock(t *testing.T) {
	root, err := os.MkdirTemp(".", ".manager-lock-transfer-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	dataDir, templateDir := filepath.Join(root, "data"), filepath.Join(root, "templates")
	if err := os.Mkdir(dataDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(templateDir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"compose.yaml", "compose.setup.yaml", "compose.dev.yaml", "Dockerfile", "setup.sh", "deny-git.conf"} {
		if err := os.WriteFile(filepath.Join(templateDir, name), []byte("template"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := AcquireWorkerDataLock(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := NewManagerWithWorkerDataLock(context.Background(), dataDir, templateDir, "docker", lock)
	if err != nil {
		_ = lock.Close()
		t.Fatal(err)
	}
	if running, err := WorkerIsRunning(dataDir); err != nil || !running {
		t.Fatalf("manager did not retain worker lock: running=%t err=%v", running, err)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	if running, err := WorkerIsRunning(dataDir); err != nil || running {
		t.Fatalf("manager close did not release worker lock: running=%t err=%v", running, err)
	}
}

func TestValidateWorkerDataDirectoryRequiresPrivateAerisRecordsAndLock(t *testing.T) {
	root, err := os.MkdirTemp(".", ".validate-worker-data-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := ValidateWorkerDataDirectory(root); err == nil {
		t.Fatal("accepted a directory without an Aeris lock marker")
	}
	if err := os.WriteFile(filepath.Join(root, ".worker.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateWorkerDataDirectory(root); err != nil {
		t.Fatalf("rejected empty preserved Aeris data directory: %v", err)
	}
	siteDir := filepath.Join(root, "example")
	if err := os.Mkdir(siteDir, 0700); err != nil {
		t.Fatal(err)
	}
	record := `{"slug":"example","project":"aeris-example-012345abcdef"}`
	if err := os.WriteFile(filepath.Join(siteDir, "site.json"), []byte(record), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateWorkerDataDirectory(root); err != nil {
		t.Fatalf("rejected valid Aeris site record: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "unrelated.txt"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateWorkerDataDirectory(root); err == nil {
		t.Fatal("accepted an unrelated top-level entry")
	}
	if err := os.Remove(filepath.Join(root, "unrelated.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0750); err != nil {
		t.Fatal(err)
	}
	if err := ValidateWorkerDataDirectory(root); err == nil {
		t.Fatal("accepted a data directory readable by group")
	}
}

func TestDecommissionReconcilesRemovedRecordWithoutDeletingData(t *testing.T) {
	root, err := os.MkdirTemp(".", ".decommission-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	siteDir := filepath.Join(root, "example")
	if err := os.Mkdir(siteDir, 0700); err != nil {
		t.Fatal(err)
	}
	rec := record{Site: Site{Slug: "example", Status: "removed"}, Project: "aeris-example-012345abcdef"}
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "site.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "site-data"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{}
	manager := &Manager{
		root: root, templates: "templates", engine: "docker",
		ctx: context.Background(), runner: runner,
	}
	manager.emergency, err = newEmergencyRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Decommission("example"); err != nil {
		t.Fatal(err)
	}
	if len(runner.args) != 1 {
		t.Fatalf("Compose calls = %d, want one", len(runner.args))
	}
	args := strings.Join(runner.args[0], " ")
	if !strings.Contains(args, "down --remove-orphans") || strings.Contains(args, "--volumes") {
		t.Fatalf("decommission command may remove data or volumes: %s", args)
	}
	if got, err := os.ReadFile(filepath.Join(siteDir, "site-data")); err != nil || string(got) != "keep" {
		t.Fatalf("site data was not preserved: %q, %v", got, err)
	}
}

func TestOwnedProjectAndNetworkValidation(t *testing.T) {
	project := "aeris-example-012345abcdef"
	if !ownedProjectName(project, "example") {
		t.Fatal("expected valid owned project name")
	}
	for _, invalid := range []string{"aeris-example-unrelated", "example-012345abcdef", project + "-extra"} {
		if ownedProjectName(invalid, "example") {
			t.Errorf("accepted unrelated project name %q", invalid)
		}
	}
	if !ownedSyncNetwork("aeris-sync-abcdef012345", project, "sync-012345abcdef") {
		t.Fatal("expected valid owned sync network")
	}
	if ownedSyncNetwork("external-network", project, "sync-012345abcdef") {
		t.Fatal("accepted unrelated sync network")
	}
}
