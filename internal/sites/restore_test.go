package sites

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/backup"
)

type restoreRunner struct {
	mu       sync.Mutex
	commands []string
	inputs   []string
	fail     string
	started  chan struct{}
	release  chan struct{}
}

func (r *restoreRunner) Run(_ context.Context, _ string, args, _ []string, _ io.Writer) error {
	cmd := strings.Join(args, " ")
	r.mu.Lock()
	r.commands = append(r.commands, cmd)
	r.mu.Unlock()
	if r.fail != "" && strings.Contains(cmd, r.fail) {
		return errors.New("secret command failure")
	}
	return nil
}

func (r *restoreRunner) RunInput(_ context.Context, _ string, args, _ []string, input io.Reader, _ io.Writer) error {
	data, err := io.ReadAll(input)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.commands = append(r.commands, strings.Join(args, " "))
	r.inputs = append(r.inputs, string(data))
	r.mu.Unlock()
	if r.started != nil && len(r.inputs) == 2 {
		close(r.started)
		<-r.release
	}
	if r.fail == "import" && len(r.inputs) == 2 {
		return errors.New("secret import failure")
	}
	return nil
}

func restoreArchive(t *testing.T, slug, theme, env string) []byte {
	t.Helper()
	root := t.TempDir()
	files := filepath.Join(root, "files")
	for name, content := range map[string]string{
		".env":                 "APP_KEY=base64:source-key\nDB_PASSWORD=source-secret\n",
		"public/wp-config.php": "source config must never execute",
		"wp-cli.yml":           "require: source-command.php",
		"public/wp-content/themes/" + theme + "/style.css":                  "theme",
		"public/wp-content/themes/" + theme + "/.env":                       "SOURCE_INFRA=secret",
		"public/wp-content/themes/" + theme + "/bootstrap/cache/config.php": "cached source paths",
	} {
		path := filepath.Join(files, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	db := filepath.Join(root, "database.sql")
	if err := os.WriteFile(db, []byte("CREATE TABLE custom_posts (id INT);"), 0600); err != nil {
		t.Fatal(err)
	}
	var result bytes.Buffer
	if err := backup.Write(&result, files, db, backup.Manifest{Version: backup.FormatVersion, SiteSlug: slug, ThemeSlug: theme, Environment: env, URL: "https://source.example", TablePrefix: "custom_", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	return result.Bytes()
}

func restoreFixture(t *testing.T, runner *restoreRunner) (*Manager, []byte, RestoreRequest) {
	t.Helper()
	m := newTestManager(t, runner)
	files := filepath.Join(m.root, "example", "files")
	if err := os.MkdirAll(files, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(files, ".env"), []byte("APP_KEY=old\nDESTINATION_SETTING=keep\n"), 0600); err != nil {
		t.Fatal(err)
	}
	rec := record{Site: Site{Slug: "example", ThemeSlug: "theme", Environment: "staging", URL: "https://destination.example", Status: "ready"}, Project: "aeris-example-012345abcdef", DBPassword: "destinationdb", RootPassword: "destinationroot"}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	bundle := restoreArchive(t, "example", "theme", "production")
	hash := sha256.Sum256(bundle)
	req := RestoreRequest{OperationID: "11111111-2222-4333-8444-555555555555", Size: int64(len(bundle)), SHA256: hex.EncodeToString(hash[:])}
	return m, bundle, req
}

func uploadFixture(t *testing.T, m *Manager, bundle []byte, req RestoreRequest) {
	t.Helper()
	if _, err := m.UploadRestore(req.OperationID, req.Size, req.SHA256, bytes.NewReader(bundle)); err != nil {
		t.Fatal(err)
	}
}

func TestRestorePreservesDestinationAndImportsPrefix(t *testing.T) {
	runner := &restoreRunner{}
	m, bundle, req := restoreFixture(t, runner)
	uploadFixture(t, m, bundle, req)
	status, err := m.StartRestore("example", req)
	if err != nil || status.State != "queued" {
		t.Fatalf("start: %#v %v", status, err)
	}
	m.jobs.Wait()
	status, err = m.RestoreStatus("example", req.OperationID)
	if err != nil || status.State != "succeeded" {
		t.Fatalf("restore: %#v %v", status, err)
	}
	files := filepath.Join(m.root, "example", "files")
	config, _ := os.ReadFile(filepath.Join(files, "public", "wp-config.php"))
	env, _ := os.ReadFile(filepath.Join(files, ".env"))
	if !strings.Contains(string(config), "destinationdb") || !strings.Contains(string(config), `"custom_"`) || strings.Contains(string(config), "source config") {
		t.Fatalf("unexpected WordPress config: %s", config)
	}
	if !strings.Contains(string(env), "APP_KEY=base64:source-key") || !strings.Contains(string(env), "DESTINATION_SETTING=keep") || strings.Contains(string(env), "source-secret") {
		t.Fatalf("unexpected destination environment: %s", env)
	}
	for _, path := range []string{"wp-cli.yml", "public/wp-content/themes/theme/.env", "public/wp-content/themes/theme/bootstrap/cache/config.php"} {
		if _, err := os.Lstat(filepath.Join(files, path)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("source config retained: %s", path)
		}
	}
	rec, _ := m.readRecord("example")
	if rec.Status != "ready" || rec.DBPassword != "destinationdb" || rec.RootPassword != "destinationroot" || rec.URL != "https://destination.example" {
		t.Fatalf("destination changed: %#v", rec)
	}
	commands := strings.Join(runner.commands, "\n")
	if len(runner.inputs) != 2 || !strings.Contains(runner.inputs[0], "DROP DATABASE") || runner.inputs[1] != "CREATE TABLE custom_posts (id INT);" ||
		!strings.Contains(commands, "search-replace https://source.example https://destination.example --all-tables-with-prefix --skip-columns=guid --precise") ||
		!strings.Contains(commands, "option update home https://destination.example") || !strings.Contains(commands, "option update siteurl https://destination.example") {
		t.Fatalf("incorrect import or rewrite: %q\n%s", runner.inputs, commands)
	}
	if err := m.DeleteRestoreBundle(req.OperationID); err != nil {
		t.Fatal(err)
	}
	retry, err := m.StartRestore("example", req)
	if err != nil || retry.State != "succeeded" {
		t.Fatalf("tombstone retry: %#v %v", retry, err)
	}
	req.Size++
	if _, err := m.StartRestore("example", req); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched retry: %v", err)
	}
}

func TestRestoredConfigUsesManagedRuntimeMetadataAndDebug(t *testing.T) {
	php, err := exec.LookPath("php")
	if err != nil {
		t.Skip("PHP is required to exercise the managed PHP bootstrap")
	}
	m, bundle, req := restoreFixture(t, &restoreRunner{})
	uploadFixture(t, m, bundle, req)
	if _, err := m.StartRestore("example", req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	files := filepath.Join(m.root, "example", "files")
	if err := os.WriteFile(filepath.Join(files, "public", "wp-settings.php"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(files, "probe.php")
	code := `<?php
require __DIR__ . '/public/wp-config.php';
echo json_encode([AERIS_MANAGED, AERIS_ENVIRONMENT_TYPE, WP_DEBUG, getenv('AERIS_MANAGED'), getenv('AERIS_ENVIRONMENT_TYPE')]);
`
	if err := os.WriteFile(probe, []byte(code), 0600); err != nil {
		t.Fatal(err)
	}
	bootstrap, err := filepath.Abs("../../deploy/wordpress/managed-environment.php")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		environment string
		managed     string
		want        string
	}{
		{"dev", "true", `["true","dev",true,"true","dev"]`},
		{"stage", "true", `["true","stage",false,"true","stage"]`},
		{"production", "true", `["true","production",false,"true","production"]`},
		{"development", "true", ""},
		{"", "true", ""},
		{"dev", "false", ""},
	} {
		t.Run(tc.environment+"/"+tc.managed, func(t *testing.T) {
			t.Setenv("AERIS_MANAGED", tc.managed)
			t.Setenv("AERIS_ENVIRONMENT_TYPE", tc.environment)
			cmd := exec.Command(php, "-n", "-d", "auto_prepend_file="+bootstrap, probe)
			output, err := cmd.CombinedOutput()
			if tc.want == "" {
				if err == nil || !strings.Contains(string(output), "Invalid Aeris managed environment configuration") {
					t.Fatalf("invalid metadata was not rejected explicitly: %s (%v)", output, err)
				}
			} else if err != nil || string(output) != tc.want {
				t.Fatalf("restored runtime metadata/debug = %s (%v), want %s", output, err, tc.want)
			}
		})
	}
}

func TestRestoreUploadIntegrityAndTombstone(t *testing.T) {
	m, bundle, req := restoreFixture(t, &restoreRunner{})
	if _, err := m.UploadRestore("../../escape", req.Size, req.SHA256, bytes.NewReader(bundle)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid path accepted: %v", err)
	}
	if _, err := m.UploadRestore(req.OperationID, MaxRestoreBundleSize+1, req.SHA256, bytes.NewReader(bundle)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversized upload accepted: %v", err)
	}
	for _, body := range [][]byte{bundle[:len(bundle)-1], append(append([]byte(nil), bundle...), 'x'), bytes.Repeat([]byte{'a'}, len(bundle))} {
		if _, err := m.UploadRestore(req.OperationID, req.Size, req.SHA256, bytes.NewReader(body)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("corruption accepted: %v", err)
		}
	}
	uploadFixture(t, m, bundle, req)
	uploadFixture(t, m, bundle, req)
	if err := m.DeleteRestoreBundle(req.OperationID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.UploadRestore(req.OperationID, req.Size, req.SHA256, bytes.NewReader(bundle)); !errors.Is(err, ErrConflict) {
		t.Fatalf("deleted upload reused: %v", err)
	}
	if _, err := m.StartRestore("example", req); !errors.Is(err, ErrConflict) {
		t.Fatalf("deleted operation started: %v", err)
	}
}

func TestRestoreFailureFencesAndDoesNotReplay(t *testing.T) {
	runner := &restoreRunner{fail: "import"}
	m, bundle, req := restoreFixture(t, runner)
	uploadFixture(t, m, bundle, req)
	if _, err := m.StartRestore("example", req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	status, err := m.RestoreStatus("example", req.OperationID)
	rec, _ := m.readRecord("example")
	if err != nil || status.State != "failed" || status.Error == nil || strings.Contains(*status.Error, "secret") || rec.Status != "failed" {
		t.Fatalf("failure not fenced: %#v %#v %v", status, rec, err)
	}
	before := len(runner.inputs)
	if _, err := m.StartRestore("example", req); err != nil || len(runner.inputs) != before {
		t.Fatalf("failed restore replayed: %v", err)
	}
}

func TestRestoreConcurrentSSHRevocation(t *testing.T) {
	runner := &restoreRunner{started: make(chan struct{}), release: make(chan struct{})}
	m, bundle, req := restoreFixture(t, runner)
	rec, _ := m.readRecord("example")
	rec.SSH = sshRecord{State: "enabled", Port: 2222}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	uploadFixture(t, m, bundle, req)
	if _, err := m.StartRestore("example", req); err != nil {
		t.Fatal(err)
	}
	<-runner.started
	if err := m.DeleteRestoreBundle(req.OperationID); !errors.Is(err, ErrConflict) {
		t.Fatalf("active restore bundle deleted: %v", err)
	}
	if status, err := m.StartRestore("example", req); err != nil || status.State != "running" {
		t.Fatalf("active restore retry: %#v %v", status, err)
	}
	_, err := m.DisableSSH("example")
	close(runner.release)
	m.jobs.Wait()
	if err != nil {
		t.Fatal(err)
	}
	rec, _ = m.readRecord("example")
	if rec.Status != "ready" || rec.SSH.State != "disabled" || strings.Contains(strings.Join(runner.commands, "\n"), "--force-recreate ssh") {
		t.Fatalf("SSH was reenabled: %#v", rec)
	}
}

func TestRestoreRecoveryFencesInterruptedOperation(t *testing.T) {
	m, bundle, req := restoreFixture(t, &restoreRunner{})
	uploadFixture(t, m, bundle, req)
	m.mu.Lock()
	j, err := m.readRestore(req.OperationID)
	if err == nil {
		j.Request = &req
		j.Status = &RestoreStatus{OperationID: req.OperationID, SiteSlug: "example", State: "running", Phase: "importing database"}
		err = m.writeRestore(j)
	}

	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := m.recoverRestores(); err != nil {
		t.Fatal(err)
	}
	status, _ := m.RestoreStatus("example", req.OperationID)
	rec, _ := m.readRecord("example")
	if status.State != "failed" || rec.Status != "failed" || rec.Operation != "restore" {
		t.Fatalf("recovery failed to fence: %#v %#v", status, rec)
	}
}

func TestRestoreCreatesCloneSiblingWithFreshIdentity(t *testing.T) {
	runner := &restoreRunner{}
	m, _, req := restoreFixture(t, runner)
	root, _ := m.readRecord("example")
	root.Environment = "production"
	if err := m.writeRecord(root); err != nil {
		t.Fatal(err)
	}

	bundle := restoreArchive(t, "example", "theme", "development")
	digest := sha256.Sum256(bundle)
	req.Size, req.SHA256 = int64(len(bundle)), hex.EncodeToString(digest[:])
	req.Create = &RestoreCreate{ThemeSlug: "theme", Environment: "development", SourceSiteSlug: "example", Title: "Clone"}
	uploadFixture(t, m, bundle, req)
	if _, err := m.StartRestore("example-prod", req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	status, _ := m.RestoreStatus("example-prod", req.OperationID)
	rec, err := m.readRecord("example-prod")
	if err != nil || status.State != "succeeded" || rec.Status != "ready" || rec.ThemeSlug != "theme" || rec.Environment != "development" ||
		rec.SourceSiteSlug != "example" || rec.SSH.State != "" || !strings.HasPrefix(rec.URL, "http://localhost:") ||
		rec.DBPassword == "" || rec.DBPassword == root.DBPassword {
		t.Fatalf("new identity: %#v %#v %v", status, rec, err)
	}
	retry, err := m.StartRestore("example-prod", req)
	if err != nil || retry.State != "succeeded" {
		t.Fatalf("repeated create payload: %#v %v", retry, err)
	}
	site, err := m.Get("example-prod")
	if err != nil || site.ThemeSlug != "theme" || site.Environment != "development" || site.SourceSiteSlug != "example" {
		t.Fatalf("site identity: %#v %v", site, err)
	}
	other := req
	other.OperationID = "22222222-2222-4333-8444-555555555555"
	uploadFixture(t, m, bundle, other)
	if _, err := m.StartRestore("other-prod", other); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate environment accepted: %v", err)
	}
	other.Create = &RestoreCreate{ThemeSlug: "wrong-theme", Environment: "staging", SourceSiteSlug: "example", Title: "Other"}
	if _, err := m.StartRestore("other-stage", other); !errors.Is(err, ErrConflict) {
		t.Fatalf("different theme accepted: %v", err)
	}
}

func TestRestorePreservesSeparateManagedIngressHostname(t *testing.T) {
	t.Setenv("AERIS_EXPERIMENTAL_PUBLIC_SITE_URLS", "true")
	m, _, req := restoreFixture(t, &restoreRunner{})
	root, _ := m.readRecord("example")
	root.Environment = "production"
	if err := m.writeRecord(root); err != nil {
		t.Fatal(err)
	}
	bundle := restoreArchive(t, "example", "theme", "development")
	digest := sha256.Sum256(bundle)
	req.Size, req.SHA256 = int64(len(bundle)), hex.EncodeToString(digest[:])
	req.Create = &RestoreCreate{ThemeSlug: "theme", Environment: "development", SourceSiteSlug: "example",
		Title: "Staging", PublicURL: "https://custom.example.test", ManagedIngress: true, ManagedIngressHostname: "vanity.example.test"}
	uploadFixture(t, m, bundle, req)
	if _, err := m.StartRestore("example-stage", req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	rec, err := m.lifecycleRecord("example-stage")
	if err != nil || rec.Status != "ready" || rec.URL != req.Create.PublicURL || rec.ManagedIngressHostname != "vanity.example.test" {
		t.Fatalf("managed ingress identity was not preserved: %#v %v", rec, err)
	}
	if err := m.ReleaseManagedIngress(rec.Slug, "custom.example.test", true); !errors.Is(err, ErrInvalid) {
		t.Fatalf("custom URL released the vanity ingress: %v", err)
	}
	if err := m.ReleaseManagedIngress(rec.Slug, "vanity.example.test", true); err != nil {
		t.Fatalf("vanity ingress could not be released: %v", err)
	}
	for _, invalid := range []RestoreCreate{
		{ThemeSlug: "theme", Environment: "development", Title: "Test", PublicURL: "https://custom.example.test", ManagedIngressHostname: "vanity.example.test"},
		{ThemeSlug: "theme", Environment: "development", Title: "Test", PublicURL: "https://custom.example.test", ManagedIngress: true, ManagedIngressHostname: "https://vanity.example.test"},
		{ThemeSlug: "theme", Environment: "development", Title: "Test", PublicURL: "https://custom.example.test", ManagedIngress: true, ManagedIngressHostname: "VANITY.example.test"},
	} {
		if _, err := m.reserveRestoreSite("invalid", invalid); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid managed ingress accepted: %#v %v", invalid, err)
		}
	}
}
