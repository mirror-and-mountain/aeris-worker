package sites

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestEditorDockerWordPress exercises WP-CLI against a disposable site and database.
func TestEditorDockerWordPress(t *testing.T) {
	if os.Getenv("AERIS_TEST_EDITOR_DOCKER") != "1" {
		t.Skip("set AERIS_TEST_EDITOR_DOCKER=1 for disposable Docker editor test")
	}
	t.Setenv("AERIS_SITE_UID", "33")
	t.Setenv("AERIS_SITE_GID", "33")
	scratch, err := os.MkdirTemp(".", ".editor-wordpress-")
	if err != nil {
		t.Fatal(err)
	}
	scratch, err = filepath.Abs(scratch)
	if err != nil {
		t.Fatal(err)
	}
	templates, err := filepath.Abs("../../deploy")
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
	suffix, err := randomHex(6)
	if err != nil {
		_ = m.Close()
		_ = os.RemoveAll(scratch)
		t.Fatal(err)
	}
	rec := record{
		Site: Site{Application: "meros", Slug: "editor-wordpress", ThemeSlug: "fixture-theme", Environment: "development",
			Status: "ready", Resources: DefaultAllocation("development")},
		Project: "aeris-editor-wordpress-" + suffix, DBPassword: "disposable-db-password",
		RootPassword: "disposable-root-password",
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cleanupCancel()
		if err := m.runLifecycleContext(cleanupCtx, rec, []string{"down", "--volumes", "--remove-orphans"}); err != nil {
			t.Errorf("cleanup disposable editor project: %v", err)
		}
		if err := m.Close(); err != nil {
			t.Error(err)
		}
		if err := os.RemoveAll(scratch); err != nil {
			t.Errorf("remove disposable editor data: %v", err)
		}
	})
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
	if err := m.runLifecycleContext(ctx, rec, []string{"up", "-d", "--wait", databaseService, appService}); err != nil {
		log, logErr := os.ReadFile(filepath.Join(m.root, rec.Slug, "lifecycle.log"))
		t.Fatalf("start disposable WordPress services: %v; log: %s (%v)", err, log, logErr)
	}
	install := `set -eu
wp core download --path=/var/www/html/public --quiet
wp config create --path=/var/www/html/public --dbname=wordpress --dbuser=wordpress --dbpass=disposable-db-password --dbhost=mariadb --quiet
wp core install --path=/var/www/html/public --url=http://editor.example.test --title=EditorFixture --admin_user=fixture --admin_email=fixture@example.test --admin_password=disposable-admin-password --skip-email --quiet
mkdir -p /var/www/html/public/wp-content/themes/fixture-theme
`
	var output strings.Builder
	if err := m.runner.Run(ctx, m.engine, m.siteComposeArgs(rec, "exec", "-T", appService, "sh", "-c", install), m.environment(rec, Request{}), &output); err != nil {
		t.Fatalf("install disposable WordPress: %v: %s", err, output.String())
	}
	editorDir := filepath.Join(m.root, rec.Slug, "editor")
	if err := os.MkdirAll(editorDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(editorDir, "password"), []byte(strings.Repeat("a", 64)), 0600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	rec.Editor.Port = listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	output.Reset()
	if err := m.runEditor(ctx, rec, []string{"up", "-d", "--build", "--no-deps", "editor"}, &output); err != nil {
		t.Fatalf("start disposable editor: %v: %s", err, output.String())
	}
	checks := []struct {
		name, script, want string
	}{
		{"theme directory", `cd "$EDITOR_WORKSPACE_PATH"; wp option get blogname`, "EditorFixture"},
		{"explicit path", `cd "$HOME"; wp --path=/var/www/html/public option get blogname`, "EditorFixture"},
		{"database export and import", `cd "$EDITOR_WORKSPACE_PATH"; wp db export "$HOME/fixture.sql" --quiet; grep -q 'CREATE TABLE' "$HOME/fixture.sql"; wp db import "$HOME/fixture.sql" --quiet; wp option get blogname`, "EditorFixture"},
	}
	for _, check := range checks {
		t.Run(check.name, func(t *testing.T) {
			var result strings.Builder
			err := m.runEditor(ctx, rec, []string{"exec", "-T", "--user", "www-data", "editor", "sh", "-ec", check.script}, &result)
			if err != nil || strings.TrimSpace(result.String()) != check.want {
				t.Fatalf("WP-CLI failed: %v: %s", err, result.String())
			}
		})
	}
}
