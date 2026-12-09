package sites

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRuntimeSafetyBackupIsVerifiedBeforeUse(t *testing.T) {
	m := backupFixture(t, &backupRunner{})
	id := "11111111-2222-4333-8444-555555555555"
	if _, err := m.StartBackup("example", id); err != nil {
		t.Fatal(err)
	}

	m.jobs.Wait()
	op, err := m.BackupStatus("example", id)
	if err != nil || op.State != "succeeded" {
		t.Fatalf("backup failed: %#v %v", op, err)
	}
	rec, err := m.readRecord("example")
	if err != nil {
		t.Fatal(err)
	}
	stage, err := m.verifyRuntimeUpgradeBackup(context.Background(), rec, op)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(stage, "database.sql"))
	if err != nil || !strings.Contains(string(data), "custom_posts") {
		t.Fatalf("verified backup has no database export: %v", err)
	}
	if err := os.RemoveAll(filepath.Dir(stage)); err != nil {
		t.Fatal(err)
	}
	wrong := rec
	wrong.URL = "https://different.example"
	if _, err := m.verifyRuntimeUpgradeBackup(context.Background(), wrong, op); err == nil {
		t.Fatal("backup from a different environment was accepted")
	}
	op.SHA256 = strings.Repeat("0", 64)
	if _, err := m.verifyRuntimeUpgradeBackup(context.Background(), rec, op); err == nil {
		t.Fatal("backup with an incorrect digest was accepted")
	}
}

func TestRuntimeSafetyBackupCannotBeDeletedWhileFenced(t *testing.T) {
	m := backupFixture(t, &backupRunner{})
	id := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	if _, err := m.StartBackup("example", id); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	rec, err := m.readRecord("example")
	if err != nil {
		t.Fatal(err)
	}
	rec.RuntimeUpgradeID = id
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteBackup("example", strings.ToUpper(id)); !errors.Is(err, ErrConflict) {
		t.Fatalf("runtime safety backup was not protected: %v", err)
	}
	rec.RuntimeUpgradeID = ""
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteBackup("example", id); err != nil {
		t.Fatalf("resolved runtime backup could not be deleted: %v", err)
	}
}
