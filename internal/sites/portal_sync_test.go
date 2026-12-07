package sites

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type nativeSyncRunner struct {
	fakeRunner
	mu        sync.Mutex
	tableCSV  string
	started   chan struct{}
	release   chan struct{}
	splitArgs [][]string
	inputArgs [][]string
	inputs    []string
}

func (r *nativeSyncRunner) Run(ctx context.Context, engine string, args, env []string, output io.Writer) error {
	if contains(args, "chown") && r.started != nil {
		close(r.started)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.release:
		}
		return nil
	}
	if contains(args, "db") && contains(args, "tables") {
		if !contains(args, "wordpress") || contains(args, "dev-tools") {
			return errors.New("table inspection must use the WordPress runtime")
		}
		r.mu.Lock()
		tables := r.tableCSV
		r.mu.Unlock()
		if tables == "" {
			tables = "wp_options,wp_posts\n"
		}
		_, err := io.WriteString(output, tables)
		return err
	}
	if contains(args, "config") && contains(args, "table_prefix") {
		if !contains(args, "wordpress") || contains(args, "dev-tools") {
			return errors.New("prefix inspection must use the WordPress runtime")
		}
		_, err := io.WriteString(output, "wp_\n")
		return err
	}
	return r.fakeRunner.Run(ctx, engine, args, env, output)
}

func (r *nativeSyncRunner) RunSplit(_ context.Context, _ string, args, _ []string, output, _ io.Writer) error {
	r.mu.Lock()
	r.splitArgs = append(r.splitArgs, append([]string(nil), args...))
	r.mu.Unlock()
	_, err := io.WriteString(output, "CREATE TABLE wp_posts (ID bigint);\n")
	return err
}

func (r *nativeSyncRunner) RunInput(_ context.Context, _ string, args, _ []string, input io.Reader, _ io.Writer) error {
	data, err := io.ReadAll(input)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.inputArgs = append(r.inputArgs, append([]string(nil), args...))
	r.inputs = append(r.inputs, string(data))
	r.mu.Unlock()
	return nil
}

func syncTestGroup(t *testing.T, runner Runner, rootEnvironment string) (*Manager, map[string]record) {
	t.Helper()
	m := newTestManager(t, runner)
	specs := []struct{ slug, environment, parent string }{
		{"root-site", rootEnvironment, ""},
	}
	for _, environment := range []string{"development", "staging", "production"} {
		if environment != rootEnvironment {
			specs = append(specs, struct{ slug, environment, parent string }{"child-" + environment, environment, "root-site"})
		}
	}
	records := make(map[string]record)
	for _, spec := range specs {
		rec := record{
			Site:    Site{Slug: spec.slug, ThemeSlug: "sample-theme", Environment: spec.environment, SourceSiteSlug: spec.parent, Status: "ready", URL: "http://" + spec.slug + ".example.test", Resources: DefaultAllocation(spec.environment)},
			Project: "aeris-" + spec.slug + "-123456abcdef", DBPassword: "db-secret", RootPassword: "root-secret",
		}
		siteFiles := filepath.Join(m.root, rec.Slug, "files", "public", "wp-content")
		for _, path := range []string{
			filepath.Join(siteFiles, "themes", "sample-theme"),
			filepath.Join(siteFiles, "plugins"),
			filepath.Join(siteFiles, "uploads"),
		} {
			if err := os.MkdirAll(path, 0700); err != nil {
				t.Fatal(err)
			}
		}
		if err := m.writeRecord(rec); err != nil {
			t.Fatal(err)
		}
		records[spec.slug] = rec
	}
	return m, records
}

func syncRequest(_ string) EnvironmentSyncRequest {
	return EnvironmentSyncRequest{
		OperationID: "12345678-1234-4234-8234-123456789abc",
		Source:      "staging",
		Destination: "development",
		Selection:   EnvironmentSyncSelection{Theme: true},
	}
}

func awaitSync(t *testing.T, m *Manager, req EnvironmentSyncRequest) EnvironmentSyncStatus {
	t.Helper()
	m.jobs.Wait()
	status, err := m.EnvironmentSyncStatus("root-site", req.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	return status
}

func TestNativeEnvironmentSyncCopiesOnlySelectedThemeAndIsIdempotent(t *testing.T) {
	runner := &nativeSyncRunner{}
	m, records := syncTestGroup(t, runner, "production")
	sourceTheme := filepath.Join(m.root, "child-staging", "files", "public", "wp-content", "themes", "sample-theme")
	destinationTheme := filepath.Join(m.root, "root-site", "files", "public", "wp-content", "themes", "sample-theme")
	if err := os.WriteFile(filepath.Join(sourceTheme, "sync-marker.txt"), []byte("from-source"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destinationTheme, "old.txt"), []byte("destination"), 0600); err != nil {
		t.Fatal(err)
	}
	writeFixture := func(base string, files map[string]string) {
		t.Helper()
		for name, contents := range files {
			path := filepath.Join(base, name)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	writeFixture(sourceTheme, map[string]string{
		".env":                       "source-env",
		".env.production":            "source-production-env",
		".git/config":                "source-git",
		".meros-sync/state":          "source-sync-state",
		"auth.json":                  "source-auth",
		"bootstrap/cache/config.php": "source-cached-config",
	})
	writeFixture(destinationTheme, map[string]string{
		".env":                       "destination-env",
		".env.local":                 "destination-local-env",
		".env.destination-only":      "destination-only-env",
		".git/config":                "destination-git",
		".meros-sync/state":          "destination-sync-state",
		"bootstrap/cache/config.php": "destination-cached-config",
	})
	req := syncRequest("")
	req.Destination = "production"
	first, err := m.StartEnvironmentSync("root-site", req)
	if err != nil || first.State != "queued" {
		t.Fatalf("start = %#v, %v", first, err)
	}
	retry, err := m.StartEnvironmentSync("root-site", req)
	if err != nil || !reflect.DeepEqual(retry, first) {
		t.Fatalf("idempotent retry = %#v, %v", retry, err)
	}
	changed := req
	changed.Selection = EnvironmentSyncSelection{Plugins: true}
	if _, err := m.StartEnvironmentSync("root-site", changed); !errors.Is(err, ErrConflict) {
		t.Fatalf("operation ID reused with a different selection: %v", err)
	}
	status := awaitSync(t, m, req)
	if status.State != "succeeded" || !status.SSHRestored || status.Error != nil {
		t.Fatalf("sync result = %#v", status)
	}
	if marker, err := os.ReadFile(filepath.Join(destinationTheme, "sync-marker.txt")); err != nil || string(marker) != "from-source" {
		t.Fatalf("selected theme not copied: %q, %v", marker, err)
	}
	if _, err := os.Stat(filepath.Join(destinationTheme, "old.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("selected directory was not replaced: %v", err)
	}
	for path, want := range map[string]string{
		".env":                  "destination-env",
		".env.local":            "destination-local-env",
		".env.destination-only": "destination-only-env",
		".git/config":           "destination-git",
		".meros-sync/state":     "destination-sync-state",
	} {
		got, err := os.ReadFile(filepath.Join(destinationTheme, path))
		if err != nil || string(got) != want {
			t.Errorf("destination-protected path %s = %q, %v; want %q", path, got, err, want)
		}
	}
	for _, path := range []string{
		".env.production", "auth.json", "bootstrap/cache/config.php",
	} {
		if _, err := os.Lstat(filepath.Join(destinationTheme, path)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("source or destination protected path unexpectedly retained: %s (%v)", path, err)
		}
	}
	site, err := m.readRecord(records["root-site"].Slug)
	if err != nil || site.Status != "ready" {
		t.Fatalf("destination state changed after success: %#v %v", site, err)
	}
	runner.fakeRunner.mu.Lock()
	defer runner.fakeRunner.mu.Unlock()
	commands := strings.Join(func() []string {
		values := make([]string, len(runner.args))
		for i := range runner.args {
			values[i] = strings.Join(runner.args[i], " ")
		}
		return values
	}(), "\n")
	if !strings.Contains(commands, " stop ") || !strings.Contains(commands, "chown") ||
		!strings.Contains(commands, " up -d --no-deps wordpress") || strings.Contains(commands, "dev-tools") || strings.Contains(commands, "ssh") {
		t.Fatalf("file-only sync invoked an unexpected command: %v", runner.args)
	}
}

func TestCopySyncTreeDoesNotFollowSourceSymlinks(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	stage := filepath.Join(root, "stage")
	outside := filepath.Join(root, "outside.txt")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(source, "linked.txt")); err != nil {
		t.Fatal(err)
	}
	sourceDir, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	err = copySyncTree(sourceDir, nil, stage, &syncCopyBudget{}, false)
	closeErr := sourceDir.Close()
	if err == nil || closeErr != nil {
		t.Fatalf("copy with a source symlink = %v, close: %v", err, closeErr)
	}
	if contents, err := os.ReadFile(outside); err != nil || string(contents) != "outside" {
		t.Fatalf("outside file changed: %q, %v", contents, err)
	}
}

func TestCopySyncTreePreservesDestinationMetadataForPluginsAndUploads(t *testing.T) {
	for _, directory := range []string{"plugins", "uploads"} {
		t.Run(directory, func(t *testing.T) {
			root := t.TempDir()
			sourcePath := filepath.Join(root, "source")
			destinationPath := filepath.Join(root, "destination")
			stage := filepath.Join(root, "stage")
			for _, path := range []string{sourcePath, destinationPath} {
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			for path, contents := range map[string]string{
				filepath.Join(sourcePath, ".env"):                      "source-env",
				filepath.Join(sourcePath, ".env.production"):           "source-production-env",
				filepath.Join(sourcePath, ".git", "config"):            "source-git",
				filepath.Join(sourcePath, ".meros-sync", "state"):      "source-sync-state",
				filepath.Join(sourcePath, "auth.json"):                 "source-auth",
				filepath.Join(destinationPath, ".env"):                 "destination-env",
				filepath.Join(destinationPath, ".git", "config"):       "destination-git",
				filepath.Join(destinationPath, ".meros-sync", "state"): "destination-sync-state",
			} {
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
					t.Fatal(err)
				}
			}
			source, err := os.Open(sourcePath)
			if err != nil {
				t.Fatal(err)
			}
			destination, err := os.Open(destinationPath)
			if err != nil {
				source.Close()
				t.Fatal(err)
			}
			copyErr := copySyncTree(source, destination, stage, &syncCopyBudget{}, false)
			closeErr := errors.Join(source.Close(), destination.Close())
			if err := errors.Join(copyErr, closeErr); err != nil {
				t.Fatal(err)
			}
			for path, want := range map[string]string{
				".env":              "destination-env",
				".git/config":       "destination-git",
				".meros-sync/state": "destination-sync-state",
			} {
				got, err := os.ReadFile(filepath.Join(stage, path))
				if err != nil || string(got) != want {
					t.Errorf("preserved %s = %q, %v; want %q", path, got, err, want)
				}
			}
			for _, path := range []string{".env.production", "auth.json"} {
				if _, err := os.Lstat(filepath.Join(stage, path)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("source metadata unexpectedly copied: %s (%v)", path, err)
				}
			}
		})
	}
}

func TestEnvironmentSyncSelectionValidationAndTableList(t *testing.T) {
	runner := &nativeSyncRunner{}
	m, _ := syncTestGroup(t, runner, "staging")
	for _, selection := range []EnvironmentSyncSelection{
		{},
		{Theme: true, Database: true, Tables: []string{"wp_posts"}},
		{Tables: []string{"wp_posts", "wp_posts"}},
		{Tables: []string{"wp_posts;DROP"}},
	} {
		req := syncRequest("")
		req.Selection = selection
		if _, err := m.StartEnvironmentSync("root-site", req); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid selection accepted: %#v (%v)", selection, err)
		}
	}
	tables, err := m.EnvironmentTables("root-site", "production")
	if err != nil || !reflect.DeepEqual(tables, []string{"wp_options", "wp_posts"}) {
		t.Fatalf("table list = %#v, %v", tables, err)
	}
	tables, err = m.SiteTables("child-production")
	if err != nil || !reflect.DeepEqual(tables, []string{"wp_options", "wp_posts"}) {
		t.Fatalf("site table list = %#v, %v", tables, err)
	}
	if _, err := m.EnvironmentTables("root-site", "invalid"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing group environment accepted: %v", err)
	}
	req := syncRequest("")
	req.Selection = EnvironmentSyncSelection{Tables: []string{"wp_missing"}}
	if _, err := m.StartEnvironmentSync("root-site", req); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown source table accepted: %v", err)
	}
}

func TestNativeDatabaseSyncUsesComposeAndPreservesDestinationIdentity(t *testing.T) {
	tests := []struct {
		name      string
		selection EnvironmentSyncSelection
		wantTable string
	}{
		{"full", EnvironmentSyncSelection{Database: true}, ""},
		{"selected-table", EnvironmentSyncSelection{Tables: []string{"wp_posts"}}, "wp_posts"},
	}
	for index, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner := &nativeSyncRunner{}
			m, records := syncTestGroup(t, runner, "production")
			req := syncRequest("")
			req.Destination, req.Selection = "production", tt.selection
			if index == 1 {
				req.OperationID = "bbbbbbbb-1234-4234-8234-123456789abc"
			}
			if _, err := m.StartEnvironmentSync("root-site", req); err != nil {
				t.Fatal(err)
			}
			status := awaitSync(t, m, req)
			if status.State != "succeeded" || !status.SSHRestored {
				t.Fatalf("database sync = %#v", status)
			}
			wantInputs := 1
			dumpIndex := 0
			if tt.selection.Database {
				wantInputs = 2
				dumpIndex = 1
			}
			exportCommand := ""
			if len(runner.splitArgs) == 1 {
				exportCommand = strings.Join(runner.splitArgs[0], " ")
			}
			if len(runner.splitArgs) != 1 || !strings.Contains(exportCommand, "mariadb-dump") ||
				len(runner.inputArgs) != wantInputs || tt.selection.Database && !strings.Contains(runner.inputs[0], "DROP DATABASE") ||
				!strings.Contains(runner.inputs[dumpIndex], "CREATE TABLE wp_posts") {
				t.Fatalf("database export/import contract: split=%v inputs=%v", runner.splitArgs, runner.inputs)
			}
			if tt.wantTable != "" && (!strings.Contains(exportCommand, "--tables") || !contains(runner.splitArgs[0], tt.wantTable)) {
				t.Fatalf("table export was not narrowly scoped: %v", runner.splitArgs[0])
			}
			runner.fakeRunner.mu.Lock()
			commands := make([]string, len(runner.args))
			for i := range runner.args {
				commands[i] = strings.Join(runner.args[i], " ")
			}
			runner.fakeRunner.mu.Unlock()
			commandText := strings.Join(commands, "\n")
			if !strings.Contains(commandText, "search-replace http://child-staging.example.test http://root-site.example.test") ||
				!strings.Contains(commandText, "option update home http://root-site.example.test") ||
				!strings.Contains(commandText, "option update siteurl http://root-site.example.test") {
				t.Fatalf("destination URLs were not preserved: %s", commandText)
			}
			if tt.wantTable != "" && (!strings.Contains(commandText, "--precise wp_posts") || strings.Contains(commandText, "--all-tables-with-prefix --skip-columns")) {
				t.Fatalf("selected table rewrite widened scope: %s", commandText)
			}
			if rec, err := m.readRecord(records["root-site"].Slug); err != nil ||
				rec.Status != "ready" || rec.DBPassword != records["root-site"].DBPassword ||
				rec.RootPassword != records["root-site"].RootPassword || rec.URL != records["root-site"].URL {
				t.Fatalf("destination infrastructure changed: %#v %v", rec, err)
			}
		})
	}
}

func TestNativeEnvironmentSyncFailureRemainsFencedUntilExplicitRecovery(t *testing.T) {
	runner := &nativeSyncRunner{}
	m, _ := syncTestGroup(t, runner, "staging")
	sourceTheme := filepath.Join(m.root, "child-production", "files", "public", "wp-content", "themes", "sample-theme")
	if err := os.RemoveAll(sourceTheme); err != nil {
		t.Fatal(err)
	}
	req := syncRequest("")
	req.Source = "production"
	req.Selection = EnvironmentSyncSelection{Theme: true}
	if _, err := m.StartEnvironmentSync("root-site", req); err != nil {
		t.Fatal(err)
	}
	status := awaitSync(t, m, req)
	if status.State != "failed" || status.Error == nil || !strings.Contains(*status.Error, "not retried") {
		t.Fatalf("failed sync result = %#v", status)
	}
	sshRequest := SSHRequest{PublicKeys: []string{testPublicKey(t)}}
	if _, err := m.ConfigureSSH("root-site", sshRequest); !errors.Is(err, ErrConflict) {
		t.Fatalf("group mutation was not fenced: %v", err)
	}
	if _, err := m.StartEnvironmentSync("root-site", req); err != nil {
		t.Fatalf("failed operation was replayed instead of returning journal: %v", err)
	}
	retained, err := m.CancelEnvironmentSync("root-site", req.OperationID, EnvironmentSyncCancelRequest{
		Source: req.Source, Destination: req.Destination, RetainFence: true,
	})
	if err != nil || retained.State != "failed" {
		t.Fatalf("retained cancellation = %#v, %v", retained, err)
	}
	op, err := m.readSyncOperation(req.OperationID)
	if err != nil || op.Resolved {
		t.Fatalf("retained cancellation released failure: %#v %v", op, err)
	}
	if _, err := m.ConfigureSSH("root-site", sshRequest); !errors.Is(err, ErrConflict) {
		t.Fatalf("retained cancellation did not fence group: %v", err)
	}
	recovered, err := m.CancelEnvironmentSync("root-site", req.OperationID, EnvironmentSyncCancelRequest{Source: req.Source, Destination: req.Destination})
	if err != nil || recovered.State != "failed" {
		t.Fatalf("cancel recovery acknowledgement = %#v, %v", recovered, err)
	}
	op, err = m.readSyncOperation(req.OperationID)
	if err != nil || !op.Resolved {
		t.Fatalf("cancel did not persist recovery acknowledgement: %#v %v", op, err)
	}
	if _, err := m.ConfigureSSH("root-site", sshRequest); errors.Is(err, ErrConflict) {
		t.Fatalf("group remains fenced after explicit recovery: %v", err)
	}
}

func TestNativeEnvironmentSyncFencesWholeGroupAndCancellationDoesNotReplay(t *testing.T) {
	runner := &nativeSyncRunner{started: make(chan struct{}), release: make(chan struct{})}
	m, _ := syncTestGroup(t, runner, "production")
	req := syncRequest("")
	req.Destination = "production"
	if _, err := m.StartEnvironmentSync("root-site", req); err != nil {
		t.Fatal(err)
	}
	select {
	case <-runner.started:
	case <-time.After(5 * time.Second):
		t.Fatal("sync did not reach its selected file operation")
	}
	sshRequest := SSHRequest{PublicKeys: []string{testPublicKey(t)}}
	if _, err := m.ConfigureSSH("child-development", sshRequest); !errors.Is(err, ErrConflict) {
		t.Fatalf("child mutation did not honor root group fence: %v", err)
	}
	if _, err := m.DisableSSH("child-staging"); !errors.Is(err, ErrConflict) {
		t.Fatalf("SSH disable bypassed group fence: %v", err)
	}
	cancelRequest := EnvironmentSyncCancelRequest{Source: req.Source, Destination: req.Destination}
	if _, err := m.CancelEnvironmentSync("root-site", req.OperationID, cancelRequest); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	status, err := m.EnvironmentSyncStatus("root-site", req.OperationID)
	if err != nil || status.State != "failed" {
		t.Fatalf("canceled operation = %#v %v", status, err)
	}
	cancelRequest.RetainFence = true
	if _, err := m.CancelEnvironmentSync("root-site", req.OperationID, cancelRequest); err != nil {
		t.Fatalf("repeat cancellation failed: %v", err)
	}
	op, err := m.readSyncOperation(req.OperationID)
	if err != nil || op.Resolved {
		t.Fatalf("repeat cancellation released failure: %#v %v", op, err)
	}
	if _, err := m.RestoreEnvironmentSync("root-site", req.OperationID); err != nil {
		t.Fatalf("operator release after inspection failed: %v", err)
	}
	op, err = m.readSyncOperation(req.OperationID)
	if err != nil || !op.Resolved {
		t.Fatalf("cancellation release did not persist: %#v %v", op, err)
	}
}

func TestNativeEnvironmentSyncCancellationAndRestartDoNotReplay(t *testing.T) {
	runner := &nativeSyncRunner{}
	m, _ := syncTestGroup(t, runner, "production")
	req := syncRequest("")
	status, err := m.CancelEnvironmentSync("root-site", req.OperationID, EnvironmentSyncCancelRequest{Source: req.Source, Destination: req.Destination})
	if err != nil || status.State != "failed" {
		t.Fatalf("pre-start cancellation = %#v, %v", status, err)
	}
	if _, err := m.StartEnvironmentSync("root-site", req); err != nil {
		t.Fatalf("cancellation tombstone did not fence the delayed request: %v", err)
	}
	repeated, err := m.CancelEnvironmentSync("root-site", req.OperationID, EnvironmentSyncCancelRequest{Source: req.Source, Destination: req.Destination})
	if err != nil || !reflect.DeepEqual(repeated, status) {
		t.Fatalf("tombstone changed: %#v, %v", repeated, err)
	}
}

func TestEnvironmentSyncRejectsNestedAndSameEnvironmentChildren(t *testing.T) {
	runner := &nativeSyncRunner{}
	m, records := syncTestGroup(t, runner, "production")
	root := records["root-site"]
	child := records["child-development"]
	child.SourceSiteSlug = root.Slug
	child.Environment = root.Environment
	if err := m.writeRecord(child); err != nil {
		t.Fatal(err)
	}
	req := syncRequest("")
	req.Source, req.Destination = "production", "development"
	if _, err := m.StartEnvironmentSync("root-site", req); !errors.Is(err, ErrConflict) {
		t.Fatalf("invalid group topology accepted: %v", err)
	}
}

func TestNativeSyncRecoveryMarksInterruptionWithoutRepeating(t *testing.T) {
	runner := &nativeSyncRunner{}
	m, _ := syncTestGroup(t, runner, "development")
	req := syncRequest("")
	op := portalSyncOperation{
		EnvironmentSyncStatus: EnvironmentSyncStatus{OperationID: req.OperationID, State: "running", SSHRestored: true},
		Root:                  "root-site", Source: req.Source, Destination: req.Destination, SourceSlug: "child-staging",
		DestinationSlug: "root-site", Selection: req.Selection, Mutated: true, Phase: "copying files",
	}
	if err := m.writeSyncOperation(op); err != nil {
		t.Fatal(err)
	}
	if err := m.recoverPortalSyncs(); err != nil {
		t.Fatal(err)
	}
	status, err := m.EnvironmentSyncStatus("root-site", req.OperationID)
	if err != nil || status.State != "failed" || status.Error == nil || !strings.Contains(*status.Error, "restarted") {
		t.Fatalf("interrupted operation = %#v, %v", status, err)
	}
	if _, err := m.StartEnvironmentSync("root-site", req); err != nil {
		t.Fatalf("interrupted operation was not idempotent: %v", err)
	}
	if _, err := m.ConfigureSSH("root-site", SSHRequest{PublicKeys: []string{testPublicKey(t)}}); !errors.Is(err, ErrConflict) {
		t.Fatalf("interrupted group was not fenced: %v", err)
	}
}

func TestLegacySyncJournalIsFencedAndNeverReplayed(t *testing.T) {
	runner := &nativeSyncRunner{}
	m, _ := syncTestGroup(t, runner, "development")
	id := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	if err := os.MkdirAll(m.syncOperationDir(), 0700); err != nil {
		t.Fatal(err)
	}
	legacy := map[string]any{
		"operation_id": id, "state": "running", "root": "root-site",
		"source": "staging", "destination": "development", "source_slug": "child-staging",
		"destination_slug": "root-site", "source_touched": true,
	}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFile(m.syncOperationPath(id, ".json"), data); err != nil {
		t.Fatal(err)
	}
	if err := m.recoverPortalSyncs(); err != nil {
		t.Fatal(err)
	}
	op, err := m.readSyncOperation(id)
	if err != nil || !op.Legacy || op.State != "failed" {
		t.Fatalf("legacy journal migration = %#v %v", op, err)
	}
	req := syncRequest("")
	req.OperationID = id
	if _, err := m.StartEnvironmentSync("root-site", req); !errors.Is(err, ErrConflict) {
		t.Fatalf("legacy operation was replayed: %v", err)
	}
}

func TestNativeSyncValidationDoesNotRequireManagedConfigOrSSH(t *testing.T) {
	runner := &nativeSyncRunner{}
	m, _ := syncTestGroup(t, runner, "staging")
	req := syncRequest("")
	req.Source, req.Destination = "staging", "development"
	if _, err := m.StartEnvironmentSync("root-site", req); err != nil {
		t.Fatalf("sync required managed JSON config or SSH setup: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		status, err := m.EnvironmentSyncStatus("root-site", req.OperationID)
		if err != nil {
			t.Fatal(err)
		}
		if status.State == "succeeded" {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("native sync did not finish")
}

var _ Runner = (*nativeSyncRunner)(nil)
