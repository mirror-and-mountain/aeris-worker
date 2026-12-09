package sites

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/backup"
)

// This uses only randomly named disposable Compose projects and empty test data.
func TestDockerRestoreSmoke(t *testing.T) {
	if os.Getenv("AERIS_DOCKER_RESTORE_SMOKE") != "1" {
		t.Skip("set AERIS_DOCKER_RESTORE_SMOKE=1 for disposable Docker restore integration")
	}
	t.Setenv("AERIS_SITE_UID", "33")
	t.Setenv("AERIS_SITE_GID", "33")
	t.Setenv("AERIS_HOST_CPU_MILLIS", "6500")
	t.Setenv("AERIS_HOST_MEMORY_MB", "6500")
	suffix, err := randomHex(6)
	if err != nil {
		t.Fatal(err)
	}
	runtimeImage := "aeris-restore-smoke-runtime-" + suffix
	devImage := "aeris-restore-smoke-dev-" + suffix
	workspace := t.TempDir()
	templates := filepath.Join(workspace, "templates")
	if err := os.Mkdir(templates, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"compose.yaml", "compose.dev.yaml", "compose.setup.yaml", "setup.sh", "deny-git.conf", "managed-environment.php"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "deploy", "wordpress", name))
		if err != nil {
			t.Fatal(err)
		}
		data = bytes.ReplaceAll(data, []byte("aeris-site-runtime:"), []byte(runtimeImage+":"))
		data = bytes.ReplaceAll(data, []byte("aeris-site-dev-tools:"), []byte(devImage+":"))
		if err := os.WriteFile(filepath.Join(templates, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	dockerfile := "FROM aeris-site-runtime:33-33 AS runtime\nUSER root\nCOPY --chmod=0644 managed-environment.php /opt/aeris/managed-environment.php\nUSER www-data\nFROM aeris-site-dev-tools:33-33 AS development-tools\nUSER root\nCOPY --chmod=0644 managed-environment.php /opt/aeris/managed-environment.php\nUSER www-data\n"
	if err := os.WriteFile(filepath.Join(templates, "Dockerfile"), []byte(dockerfile), 0600); err != nil {
		t.Fatal(err)
	}
	m, err := newManager(context.Background(), filepath.Join(workspace, "state"), templates, "docker", commandRunner{})
	if err != nil {
		t.Fatal(err)
	}
	m.demoCancel()
	<-m.demoDone
	m.checkReady = func(context.Context, record) error { return nil }
	m.publicURLs = true
	t.Cleanup(func() {
		m.jobs.Wait()
		for _, slug := range []string{"smoke-source", "smoke-dest", "smoke-demo", "smoke-demo-bad"} {
			rec, err := m.lifecycleRecord(slug)
			if err == nil {
				if err := m.runLifecycle(rec, []string{"down", "--volumes", "--remove-orphans"}); err != nil {
					t.Errorf("cleanup disposable project %s: %v", rec.Project, err)
				}
			}
		}
		if err := m.Close(); err != nil {
			t.Error(err)
		}
		for _, image := range []string{runtimeImage + ":33-33", devImage + ":33-33"} {
			if err := exec.Command("docker", "image", "inspect", image).Run(); err == nil {
				if output, err := exec.Command("docker", "image", "rm", image).CombinedOutput(); err != nil {
					t.Errorf("remove disposable image %s: %v: %s", image, err, output)
				}
			}
		}
	})
	m.mu.Lock()
	allocation := DefaultAllocation("development")
	allocation.Setup = ServiceLimit{250, 256}
	allocation.SSH = ServiceLimit{100, 64}
	allocation.DevTools = ServiceLimit{250, 128}
	allocation.Editor = ServiceLimit{100, 64}
	allocation.TestDB = ServiceLimit{100, 128}
	source, err := m.reserveRestoreSite("smoke-source", RestoreCreate{ThemeSlug: "theme", Environment: "development", Title: "Source", Resources: &allocation}, nil)
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	run := func(rec record, args ...string) {
		t.Helper()
		output.Reset()
		if err := m.restoreCommand(rec, args, nil, &output); err != nil {
			t.Fatalf("docker command failed: %v: %s", err, output.String())
		}
	}
	if err := m.runLifecycle(source, []string{"up", "-d", "--wait", "mariadb"}); err != nil {
		t.Fatal(err)
	}
	run(source, "run", "--build", "--rm", "--no-deps", "--user", "0", "--entrypoint", "chown", "wordpress", "-R", "33:33", "/var/www/html")
	wp := func(rec record, args ...string) string {
		t.Helper()
		command := []string{"run", "--rm", "--no-deps", "--entrypoint", "wp", "wordpress", "--path=/var/www/html/public", "--skip-plugins", "--skip-themes"}
		run(rec, append(command, args...)...)
		return output.String()
	}
	wp(source, "core", "download")
	files := filepath.Join(m.root, source.Slug, "files")
	config := fmt.Sprintf("<?php\ndefine('DB_NAME','wordpress'); define('DB_USER','wordpress'); define('DB_PASSWORD','%s'); define('DB_HOST','mariadb'); $table_prefix='custom_'; define('ABSPATH',__DIR__.'/'); require_once ABSPATH.'wp-settings.php';\n", source.DBPassword)
	if err := os.WriteFile(filepath.Join(files, "public", "wp-config.php"), []byte(config), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(files, ".env"), []byte("APP_KEY=base64:disposable-test-key\n"), 0600); err != nil {
		t.Fatal(err)
	}
	theme := filepath.Join(files, "public", "wp-content", "themes", "theme")
	if err := os.MkdirAll(theme, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(theme, "style.css"), []byte("/* Theme Name: Test */"), 0644); err != nil {
		t.Fatal(err)
	}
	run(source, "run", "--rm", "--no-deps", "--user", "0", "--entrypoint", "chown", "wordpress", "-R", "33:33", "/var/www/html")
	wp(source, "core", "install", "--url=https://source.example", "--title=Test", "--admin_user=admin", "--admin_password=disposable-test-password", "--admin_email=admin@example.test", "--skip-email")
	wp(source, "eval", `update_option("restore_serialized", ["url" => "https://source.example"]);`)
	db := filepath.Join(workspace, "database.sql")
	dump, err := os.Create(db)
	if err != nil {
		t.Fatal(err)
	}
	script := `export MYSQL_PWD="$MARIADB_PASSWORD"; exec mariadb-dump --skip-ssl --host=127.0.0.1 --user="$MARIADB_USER" --single-transaction --routines --triggers --events -- "$MARIADB_DATABASE"`
	args := []string{"compose", "-p", source.Project, "-f", filepath.Join(templates, "compose.yaml"), "exec", "-T", "mariadb", "sh", "-c", script}
	output.Reset()
	if err := m.runner.(splitRunner).RunSplit(m.ctx, "docker", args, m.environment(source, Request{}), dump, &output); err != nil {
		t.Fatalf("dump failed: %v: %s", err, output.String())
	}
	if err := dump.Close(); err != nil {
		t.Fatal(err)
	}
	var bundle bytes.Buffer
	manifest := backup.Manifest{Version: backup.FormatVersion, SiteSlug: "smoke-source", ThemeSlug: "theme", Environment: "development", URL: "https://source.example", TablePrefix: "custom_", CreatedAt: time.Now().UTC(), RuntimeRecorded: true}
	if err := backup.Write(&bundle, files, db, manifest); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(bundle.Bytes())
	req := RestoreRequest{OperationID: "12345678-2222-4333-8444-555555555555", Size: int64(bundle.Len()), SHA256: hex.EncodeToString(digest[:]), Create: &RestoreCreate{ThemeSlug: "theme", Environment: "development", Title: "Destination", Resources: &allocation}, ExternalSource: &RestoreExternalSource{SiteSlug: "smoke-source", Environment: "development"}}
	if _, err := m.UploadRestore(req.OperationID, req.Size, req.SHA256, bytes.NewReader(bundle.Bytes())); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartRestore("smoke-dest", req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	status, err := m.RestoreStatus("smoke-dest", req.OperationID)
	if err != nil || status.State != "succeeded" {
		log, _ := os.ReadFile(filepath.Join(m.root, "smoke-dest", "restore.log"))
		lifecycle, _ := os.ReadFile(filepath.Join(m.root, "smoke-dest", "lifecycle.log"))
		t.Fatalf("restore failed: %#v %v\n%s\n%s", status, err, log, lifecycle)
	}
	dest, err := m.lifecycleRecord("smoke-dest")
	if err != nil {
		t.Fatal(err)
	}
	if dest.ThemeSlug != "theme" || dest.Environment != "development" || dest.SourceSiteSlug != "" ||
		dest.DBPassword == source.DBPassword || dest.RootPassword == source.RootPassword ||
		dest.Port == source.Port || dest.URL != fmt.Sprintf("http://localhost:%d", dest.Port) {
		t.Fatal("new destination identity, credentials or automatic port were not isolated")
	}
	destFiles := filepath.Join(m.root, dest.Slug, "files")
	destConfig, err := os.ReadFile(filepath.Join(destFiles, "public", "wp-config.php"))
	if err != nil || !bytes.Contains(destConfig, []byte(dest.DBPassword)) || bytes.Contains(destConfig, []byte(source.DBPassword)) || !bytes.Contains(destConfig, []byte(`"custom_"`)) {
		t.Fatal("destination configuration did not retain its database credentials and source prefix")
	}
	env, err := os.ReadFile(filepath.Join(destFiles, ".env"))
	if err != nil || !bytes.Contains(env, []byte("APP_KEY=base64:disposable-test-key\n")) {
		t.Fatal("source application key was not restored")
	}
	value := wp(dest, "option", "get", "restore_serialized", "--format=json")
	lines := strings.Split(strings.TrimSpace(value), "\n")
	var restored map[string]string
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &restored); err != nil || restored["url"] != dest.URL {
		t.Fatalf("serialized URL was not rewritten: %s", value)
	}
	meta := wp(dest, "user", "meta", "get", "1", "custom_capabilities", "--format=json")
	if !strings.Contains(meta, `"administrator":true`) {
		t.Fatalf("prefix-dependent user metadata was not preserved: %s", meta)
	}
	if err := os.WriteFile(filepath.Join(destFiles, ".env"), []byte("APP_KEY=old-key\nDESTINATION_SETTING=keep\n"), 0600); err != nil {
		t.Fatal(err)
	}
	existing := req
	existing.OperationID = "23456789-2222-4333-8444-555555555555"
	existing.Create = nil
	if _, err := m.UploadRestore(existing.OperationID, existing.Size, existing.SHA256, bytes.NewReader(bundle.Bytes())); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartRestore(dest.Slug, existing); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	status, err = m.RestoreStatus(dest.Slug, existing.OperationID)
	if err != nil || status.State != "succeeded" {
		log, _ := os.ReadFile(filepath.Join(m.root, dest.Slug, "restore.log"))
		t.Fatalf("existing restore failed: %#v %v\n%s", status, err, log)
	}
	after, err := m.lifecycleRecord(dest.Slug)
	if err != nil || after.DBPassword != dest.DBPassword || after.RootPassword != dest.RootPassword ||
		after.Port != dest.Port || after.URL != dest.URL || after.Project != dest.Project {
		t.Fatal("existing destination infrastructure was changed")
	}
	env, err = os.ReadFile(filepath.Join(destFiles, ".env"))
	if err != nil || !bytes.Contains(env, []byte("APP_KEY=base64:disposable-test-key\n")) || !bytes.Contains(env, []byte("DESTINATION_SETTING=keep\n")) {
		t.Fatal("existing destination settings or source application key were not preserved")
	}
	value = wp(after, "option", "get", "restore_serialized", "--format=json")
	lines = strings.Split(strings.TrimSpace(value), "\n")
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &restored); err != nil || restored["url"] != dest.URL {
		t.Fatalf("existing destination serialized URL was not rewritten: %s", value)
	}

	demoReq := req
	demoReq.OperationID = "34567890-2222-4333-8444-555555555555"
	demoReq.Create = &RestoreCreate{ThemeSlug: "theme", Environment: "development", Title: "Demo",
		PublicURL: "https://demo.example.test", ManagedIngress: true, Resources: &allocation}
	if _, err := m.UploadRestore(demoReq.OperationID, demoReq.Size, demoReq.SHA256, bytes.NewReader(bundle.Bytes())); err != nil {
		t.Fatal(err)
	}
	demo := DemoRestoreRequest{Restore: demoReq, Options: DemoRestoreOptions{LifetimeSeconds: 3600, ResetTables: []string{"custom_posts"}},
		Administrator: WordPressAdministratorRequest{Username: "demo", Email: "demo@example.test", Password: "disposable-demo-password"}}
	if _, err := m.StartDemoRestore("smoke-demo", demo); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	status, err = m.RestoreStatus("smoke-demo", demoReq.OperationID)
	if err != nil || status.State != "succeeded" {
		log, _ := os.ReadFile(filepath.Join(m.root, "smoke-demo", "restore.log"))
		t.Fatalf("demo restore failed: %#v %v\n%s", status, err, log)
	}
	demoRecord, err := m.lifecycleRecord("smoke-demo")
	if err != nil || demoRecord.Demo == nil || demoRecord.Demo.ExpiresAt == nil {
		t.Fatalf("demo expiry missing: %#v %v", demoRecord.Demo, err)
	}
	lastLine := func(output string) string {
		lines := strings.Split(strings.TrimSpace(output), "\n")
		return lines[len(lines)-1]
	}
	users := lastLine(wp(demoRecord, "user", "list", "--field=user_login", "--format=json"))
	if users != `["demo"]` {
		t.Fatalf("source users not replaced: %s", users)
	}
	result := wp(demoRecord, "eval", `echo wp_check_password("disposable-demo-password", get_user_by("login", "demo")->user_pass) && user_can(get_user_by("login", "demo"), "manage_options") ? "valid" : "invalid";`)
	if lastLine(result) != "valid" {
		t.Fatalf("demo administrator cannot authenticate: %s", result)
	}
	if posts := lastLine(wp(demoRecord, "eval", `global $wpdb; echo $wpdb->get_var("SELECT COUNT(*) FROM custom_posts");`)); posts != "0" {
		t.Fatalf("selected demo table was not reset: %s", posts)
	}
	volume := demoRecord.Project + "_mariadb_data"
	if err := exec.Command("docker", "volume", "inspect", volume).Run(); err != nil {
		t.Fatalf("demo database volume was not created: %v", err)
	}
	m.mu.Lock()
	m.emergency.mu.Lock()
	expired := time.Now().Add(-time.Second).UTC()
	demoRecord.Demo.ExpiresAt = &expired
	err = m.writeRecord(demoRecord)
	m.emergency.mu.Unlock()
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	m.checkDemoExpiries(context.Background(), time.Now())
	expiredDemo, err := m.lifecycleRecord(demoRecord.Slug)
	if err != nil || expiredDemo.Status != "removed" || !expiredDemo.ConfirmedStopped || !expiredDemo.ManagedIngress || !expiredDemo.Demo.DataDestroyed {
		t.Fatalf("demo expiry did not destroy data while retaining ingress: %#v %v", expiredDemo, err)
	}
	if entries, err := os.ReadDir(filepath.Join(m.root, demoRecord.Slug, "files")); err != nil || len(entries) != 0 {
		t.Fatalf("expired demo files were not destroyed: %v %v", entries, err)
	}
	if err := exec.Command("docker", "volume", "inspect", volume).Run(); err == nil {
		t.Fatal("expired demo database volume was not destroyed")
	}
	if err := m.Purge(demoRecord.Slug, demoRecord.Slug); !errors.Is(err, ErrConflict) {
		t.Fatalf("expired demo bypassed ingress cleanup: %v", err)
	}
	if err := m.Purge(dest.Slug, dest.Slug); err != nil {
		t.Fatal(err)
	}
	demo.Restore.OperationID = "45678901-2222-4333-8444-555555555555"
	demo.Options.ResetTables = []string{"custom_nonexistent"}
	if _, err := m.UploadRestore(demo.Restore.OperationID, demo.Restore.Size, demo.Restore.SHA256, bytes.NewReader(bundle.Bytes())); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartDemoRestore("smoke-demo-bad", demo); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	status, err = m.RestoreStatus("smoke-demo-bad", demo.Restore.OperationID)
	if err != nil || status.State != "failed" {
		t.Fatalf("invalid table did not fail demo restore: %#v %v", status, err)
	}
	failed, err := m.lifecycleRecord("smoke-demo-bad")
	if err != nil || failed.Demo == nil || failed.Demo.ExpiresAt != nil {
		t.Fatalf("failed demo has unexpected lifetime: %#v %v", failed, err)
	}
	running, err := exec.Command("docker", "ps", "--filter", "label=com.docker.compose.project="+failed.Project,
		"--filter", "label=com.docker.compose.service=wordpress", "--format", "{{.ID}}").Output()
	if err != nil || len(bytes.TrimSpace(running)) != 0 {
		t.Fatalf("failed reset left WordPress running: %s %v", running, err)
	}
}
