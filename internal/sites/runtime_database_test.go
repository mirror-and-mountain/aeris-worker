package sites

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRuntimeDatabaseStorageRetainsAndValidatesGenerations(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	rec := record{Site: Site{Application: "meros", Slug: "example", Environment: "development"}, Project: "aeris-example-012345abcdef"}
	if err := os.Mkdir(filepath.Join(m.root, rec.Slug), 0700); err != nil {
		t.Fatal(err)
	}

	first := "database-runtime-" + strings.Repeat("a", 32)
	second := "database-runtime-" + strings.Repeat("b", 32)
	for _, name := range []string{first, second} {
		if err := os.Mkdir(filepath.Join(m.root, rec.Slug, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	rec.RetainedDatabases = []string{first, second}
	rec.DatabaseDirectory = second
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	got, err := m.readRecord(rec.Slug)
	if err != nil {
		t.Fatal(err)
	}
	env := strings.Join(m.environment(got, Request{}), "\n")
	if !strings.Contains(env, "SITE_DB_STORAGE="+filepath.Join(m.root, rec.Slug, second)) {
		t.Fatal("active runtime database was not selected")
	}
	dirs := m.quotaDirectories(got)
	if !contains(dirs, filepath.Join(m.root, rec.Slug, first)) || !contains(dirs, filepath.Join(m.root, rec.Slug, second)) {
		t.Fatal("retained runtime databases were omitted from quota verification")
	}
	for _, invalid := range []record{
		{RetainedDatabases: []string{"../database-runtime-" + strings.Repeat("a", 32)}},
		{RetainedDatabases: []string{first, first}},
		{DatabaseDirectory: second, RetainedDatabases: []string{first}},
	} {
		invalid.Slug = rec.Slug
		if err := m.validateDatabaseDirectories(invalid); err == nil {
			t.Fatalf("unsafe database binding was accepted: %#v", invalid)
		}
	}
	if err := os.Remove(filepath.Join(m.root, rec.Slug, first)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(m.root, rec.Slug, first)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.readRecord(rec.Slug); err == nil {
		t.Fatal("symlinked retained database was accepted")
	}
}

func TestRuntimeUpgradeFenceCoversEnvironmentGroup(t *testing.T) {
	m, records := syncTestGroup(t, &fakeRunner{}, "development")
	fenced := records["child-staging"]
	fenced.RuntimeUpgradeID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	if err := m.writeRecord(fenced); err != nil {
		t.Fatal(err)
	}
	for _, rec := range records {
		if err := m.syncConflictLocked(rec); !errors.Is(err, ErrConflict) {
			t.Fatalf("environment %s was not fenced: %v", rec.Slug, err)
		}
	}
	fenced.RuntimeUpgradeID = strings.ToUpper(fenced.RuntimeUpgradeID)
	if err := m.writeRecord(fenced); err != nil {
		t.Fatal(err)
	}
	if _, err := m.readRecord(fenced.Slug); err == nil {
		t.Fatal("noncanonical runtime upgrade ID was accepted")
	}
}
