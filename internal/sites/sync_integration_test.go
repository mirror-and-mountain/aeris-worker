package sites

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDockerNativeEnvironmentSyncSmoke(t *testing.T) {
	if os.Getenv("AERIS_DOCKER_NATIVE_SYNC_SMOKE") != "1" {
		t.Skip("set AERIS_DOCKER_NATIVE_SYNC_SMOKE=1 to run disposable Docker sync integration")
	}
	t.Setenv("AERIS_SITE_UID", "33")
	t.Setenv("AERIS_SITE_GID", "33")
	templates, err := filepath.Abs("../../deploy/wordpress")
	if err != nil {
		t.Fatal(err)
	}
	scratch, err := os.MkdirTemp(".", ".docker-native-sync-")
	if err != nil {
		t.Fatal(err)
	}
	scratch, err = filepath.Abs(scratch)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	m, err := newManager(ctx, filepath.Join(scratch, "worker"), templates, "docker", commandRunner{})
	if err != nil {
		_ = os.RemoveAll(scratch)
		t.Fatal(err)
	}
	m.checkReady = func(context.Context, record) error { return nil }
	var records []record
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cleanupCancel()
		m.ctx = cleanupCtx
		for i := len(records) - 1; i >= 0; i-- {
			if err := m.runLifecycle(records[i], []string{"down", "--volumes", "--remove-orphans"}); err != nil {
				t.Errorf("cleanup disposable project %s: %v", records[i].Project, err)
			}
		}
		if err := m.Close(); err != nil {
			t.Error(err)
		}
		if err := os.RemoveAll(scratch); err != nil {
			t.Errorf("remove disposable sync data: %v", err)
		}
	})

	for _, spec := range []struct {
		slug, environment, parent, siteURL string
	}{
		{"smoke-root", "production", "", "http://smoke-root.example.test"},
		{"smoke-stage", "staging", "smoke-root", "http://smoke-stage.example.test"},
	} {
		suffix, err := randomHex(6)
		if err != nil {
			t.Fatal(err)
		}
		rec := record{
			Site:    Site{Slug: spec.slug, ThemeSlug: "theme", Environment: spec.environment, SourceSiteSlug: spec.parent, URL: spec.siteURL, Status: "ready"},
			Project: "aeris-" + spec.slug + "-" + suffix, DBPassword: "disposable-db-password", RootPassword: "disposable-root-password",
		}
		public := filepath.Join(m.root, rec.Slug, "files", "public")
		if err := os.MkdirAll(public, 0777); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(public, 0777); err != nil {
			t.Fatal(err)
		}
		if err := m.writeRecord(rec); err != nil {
			t.Fatal(err)
		}
		records = append(records, rec)
		if err := m.runLifecycle(rec, []string{"up", "-d", "--wait", "mariadb", "dev-tools", "wordpress"}); err != nil {
			t.Fatalf("start disposable database and WordPress services: %v", err)
		}
		script := `set -eu
wp core download --path=/var/www/html/public --quiet
wp config create --path=/var/www/html/public --dbname=wordpress --dbuser=wordpress --dbpass=disposable-db-password --dbhost=mariadb --quiet
wp core install --path=/var/www/html/public --url="$1" --title=Smoke --admin_user=smoke --admin_email=smoke@example.test --admin_password=disposable-admin-password --skip-email --quiet
`
		args := m.siteComposeArgs(rec, "exec", "-T", "dev-tools", "sh", "-c", script, "native-sync-install", rec.URL)
		var output strings.Builder
		if err := m.runner.Run(ctx, m.engine, args, m.environment(rec, Request{}), &output); err != nil {
			t.Fatalf("install disposable WordPress site: %v: %s", err, output.String())
		}
	}
	source := records[1]
	sourceArgs := m.siteComposeArgs(source, "exec", "-T", "dev-tools", "wp", "--path=/var/www/html/public", "eval",
		`update_option("sync_serialized", ["url" => "http://smoke-stage.example.test"]);`)
	if err := m.runner.Run(ctx, m.engine, sourceArgs, m.environment(source, Request{}), nil); err != nil {
		t.Fatalf("seed serialized source option: %v", err)
	}
	req := EnvironmentSyncRequest{
		OperationID: "12345678-1234-4234-8234-123456789abc", Source: "staging", Destination: "production",
		Selection: EnvironmentSyncSelection{Database: true},
	}
	if _, err := m.StartEnvironmentSync("smoke-root", req); err != nil {
		t.Fatalf("start isolated native database sync: %v", err)
	}
	m.jobs.Wait()
	status, err := m.EnvironmentSyncStatus("smoke-root", req.OperationID)
	if err != nil || status.State != "succeeded" {
		log, _ := os.ReadFile(filepath.Join(m.root, "smoke-root", "sync.log"))
		t.Fatalf("native database sync = %#v %v\n%s", status, err, log)
	}
	target := records[0]
	args := m.siteComposeArgs(target, "exec", "-T", "dev-tools", "wp", "--path=/var/www/html/public", "option", "get", "sync_serialized", "--format=json")
	var output strings.Builder
	if err := m.runner.Run(ctx, m.engine, args, m.environment(target, Request{}), &output); err != nil {
		t.Fatalf("read destination serialized option: %v", err)
	}
	var value map[string]string
	if err := json.Unmarshal([]byte(strings.TrimSpace(output.String())), &value); err != nil || value["url"] != target.URL {
		t.Fatalf("serialized URL was not rewritten to destination identity: %s (%v)", output.String(), err)
	}
	wp := func(rec record, arguments ...string) string {
		t.Helper()
		base := []string{"exec", "-T", "dev-tools", "wp", "--path=/var/www/html/public"}
		var result strings.Builder
		if err := m.runner.Run(ctx, m.engine, m.siteComposeArgs(rec, append(base, arguments...)...), m.environment(rec, Request{}), &result); err != nil {
			t.Fatalf("run disposable WordPress command: %v: %s", err, result.String())
		}
		return strings.TrimSpace(result.String())
	}
	wp(source, "eval", `update_option("sync_serialized", ["url" => "http://smoke-stage.example.test/selected"]);`)
	postID := wp(target, "post", "create", "--post_title=Destination-only post", "--post_status=publish", "--porcelain")
	wp(target, "option", "update", "destination_only", "replace-this-options-row")
	paths := map[string]string{
		"theme": "themes/theme", "plugins": "plugins", "uploads": "uploads",
	}
	for _, rec := range records {
		for name, relative := range paths {
			dir := filepath.Join(m.root, rec.Slug, "files", "public", "wp-content", filepath.FromSlash(relative))
			if err := os.MkdirAll(dir, 0777); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "sync-marker.txt"), []byte(rec.Slug+"-"+name), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	selected := EnvironmentSyncRequest{
		OperationID: "12345678-1234-4234-8234-123456789abd", Source: "staging", Destination: "production",
		Selection: EnvironmentSyncSelection{Theme: true, Plugins: true, Uploads: true, Tables: []string{"wp_options"}},
	}
	if tables, err := m.SiteTables(source.Slug); err != nil || !contains(tables, "wp_options") {
		t.Fatalf("source table catalog = %v (%v)", tables, err)
	}
	if _, err := m.StartEnvironmentSync("smoke-root", selected); err != nil {
		t.Fatalf("start selected-table and file sync: %v", err)
	}
	m.jobs.Wait()
	status, err = m.EnvironmentSyncStatus("smoke-root", selected.OperationID)
	if err != nil || status.State != "succeeded" {
		log, _ := os.ReadFile(filepath.Join(m.root, "smoke-root", "sync.log"))
		t.Fatalf("selected-table and file sync = %#v %v\n%s", status, err, log)
	}
	if got := wp(target, "post", "get", postID, "--field=post_title"); got != "Destination-only post" {
		t.Fatalf("unselected posts table changed: %q", got)
	}
	var selectedValue map[string]string
	if data := wp(target, "option", "get", "sync_serialized", "--format=json"); json.Unmarshal([]byte(data), &selectedValue) != nil || selectedValue["url"] != target.URL+"/selected" {
		t.Fatalf("selected options table was not rewritten: %s", data)
	}
	for name, relative := range paths {
		dir := filepath.Join(m.root, target.Slug, "files", "public", "wp-content", filepath.FromSlash(relative))
		if marker, err := os.ReadFile(filepath.Join(dir, "sync-marker.txt")); err != nil || string(marker) != source.Slug+"-"+name {
			t.Fatalf("selected %s tree was not copied: %q (%v)", name, marker, err)
		}
	}
	wp(source, "option", "update", "untouched_option", "stage-database")
	for _, name := range []string{"plugins", "uploads"} {
		marker := filepath.Join(m.root, source.Slug, "files", "public", "wp-content", filepath.FromSlash(paths[name]), "sync-marker.txt")
		if err := os.WriteFile(marker, []byte("unselected-stage-"+name), 0644); err != nil {
			t.Fatal(err)
		}
	}
	themeOnly := EnvironmentSyncRequest{
		OperationID: "12345678-1234-4234-8234-123456789abe", Source: "production", Destination: "staging",
		Selection: EnvironmentSyncSelection{Theme: true},
	}
	if _, err := m.StartEnvironmentSync("smoke-root", themeOnly); err != nil {
		t.Fatalf("start reverse theme-only sync: %v", err)
	}
	m.jobs.Wait()
	if status, err := m.EnvironmentSyncStatus("smoke-root", themeOnly.OperationID); err != nil || status.State != "succeeded" {
		t.Fatalf("theme-only sync = %#v %v", status, err)
	}
	if got := wp(source, "option", "get", "untouched_option"); got != "stage-database" {
		t.Fatalf("theme-only sync changed unselected database content: %q", got)
	}
	for _, name := range []string{"plugins", "uploads"} {
		marker := filepath.Join(m.root, source.Slug, "files", "public", "wp-content", filepath.FromSlash(paths[name]), "sync-marker.txt")
		if data, err := os.ReadFile(marker); err != nil || string(data) != "unselected-stage-"+name {
			t.Fatalf("theme-only sync changed unselected %s: %q (%v)", name, data, err)
		}
	}
	for _, rec := range records {
		persisted, err := m.readRecord(rec.Slug)
		if err != nil || persisted.DBPassword != "disposable-db-password" || persisted.RootPassword != rec.RootPassword || persisted.URL != rec.URL {
			t.Fatal(fmt.Sprintf("test infrastructure credentials unexpectedly changed for %s", rec.Slug))
		}
	}
}
