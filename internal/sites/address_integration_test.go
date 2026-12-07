package sites

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDockerAddressSmoke(t *testing.T) {
	if os.Getenv("AERIS_DOCKER_ADDRESS_SMOKE") != "1" {
		t.Skip("set AERIS_DOCKER_ADDRESS_SMOKE=1 for disposable Docker integration")
	}
	t.Setenv("AERIS_SITE_UID", "35431")
	t.Setenv("AERIS_SITE_GID", "35431")
	t.Setenv("AERIS_EXPERIMENTAL_PUBLIC_SITE_URLS", "true")
	templates, err := filepath.Abs("../../deploy/wordpress")
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(context.Background(), filepath.Join(t.TempDir(), "worker"), templates, "docker")
	if err != nil {
		t.Fatal(err)
	}
	suffix, err := randomHex(6)
	if err != nil {
		t.Fatal(err)
	}
	port, err := choosePort(nil)
	if err != nil {
		t.Fatal(err)
	}
	rec := record{Site: Site{Slug: "address-smoke", ThemeSlug: "theme", Environment: "development", Port: port, URL: "https://old.example.test", Status: "ready"},
		Project: "aeris-address-smoke-" + suffix, DBPassword: "disposable-db-password", RootPassword: "disposable-root-password"}
	dir := filepath.Join(m.root, rec.Slug, "files", "public")
	if err := os.MkdirAll(dir, 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(dir), 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.Purge(rec.Slug, rec.Slug); err != nil {
			t.Errorf("cleanup disposable address site: %v", err)
		}
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	base := []string{"compose", "-p", rec.Project, "-f", filepath.Join(templates, "compose.yaml")}
	run := func(args ...string) error {
		command := append(append([]string{}, base...), args...)
		return m.runner.Run(m.ctx, m.engine, command, m.environment(rec, Request{}), io.Discard)
	}
	if err := run("up", "-d", "mariadb"); err != nil {
		t.Fatal(err)
	}
	healthy := false
	for i := 0; i < 60; i++ {
		if run("exec", "-T", "mariadb", "healthcheck.sh", "--connect", "--innodb_initialized") == nil {
			healthy = true
			break
		}
		time.Sleep(time.Second)
	}
	if !healthy {
		t.Fatal("disposable database did not become healthy")
	}
	if err := run("up", "-d", "--no-deps", "wordpress"); err != nil {
		t.Fatal(err)
	}
	wp := func(args ...string) error {
		return run(append([]string{"exec", "-T", "wordpress", "wp", "--path=/var/www/html/public"}, args...)...)
	}
	if err := wp("core", "download", "--quiet"); err != nil {
		t.Fatalf("download disposable WordPress: %v", err)
	}
	if err := wp("config", "create", "--dbname=wordpress", "--dbuser=wordpress", "--dbpass=disposable-db-password", "--dbhost=mariadb", "--skip-check", "--quiet"); err != nil {
		t.Fatalf("configure disposable WordPress: %v", err)
	}
	if err := wp("core", "install", "--url=https://old.example.test", "--title=Smoke", "--admin_user=smoke", "--admin_password=disposable-admin-password", "--admin_email=smoke@example.test", "--skip-email", "--quiet"); err != nil {
		t.Fatalf("install disposable WordPress: %v", err)
	}
	admin := WordPressAdministratorRequest{Username: "new-admin", Email: "new-admin@example.test", Password: `disposable-$"password\123`}
	if err := m.CreateWordPressAdministrator(rec.Slug, admin); err != nil {
		t.Fatalf("create WordPress administrator: %v", err)
	}
	if err := m.CreateWordPressAdministrator(rec.Slug, admin); !errors.Is(err, ErrWordPressUserExists) {
		t.Fatalf("duplicate administrator was not rejected: %v", err)
	}
	duplicateEmail := admin
	duplicateEmail.Username = "another-user"
	if err := m.CreateWordPressAdministrator(rec.Slug, duplicateEmail); !errors.Is(err, ErrWordPressUserExists) {
		t.Fatalf("duplicate email was not rejected: %v", err)
	}
	check := `$d=json_decode(stream_get_contents(STDIN),true); $u=get_user_by("login",$d["username"]); echo wp_json_encode(["ok"=>$u && $u->user_email===$d["email"] && in_array("administrator",$u->roles,true) && wp_check_password($d["password"],$u->user_pass,$u->ID)]);`
	input, _ := json.Marshal(admin)
	outAdmin := &boundedOutput{limit: 4096}
	args := append(append([]string{}, base...), "exec", "-T", "wordpress", "wp", "--path=/var/www/html/public", "eval", check, "--skip-plugins", "--skip-themes", "--no-color")
	if err := m.runner.(inputRunner).RunInput(m.ctx, m.engine, args, m.environment(rec, Request{}), bytes.NewReader(input), outAdmin); err != nil ||
		strings.TrimSpace(outAdmin.buffer.String()) != `{"ok":true}` {
		t.Fatalf("WordPress administrator identity, role or password was not verified: %v", err)
	}
	if err := wp("option", "add", "aeris_smoke", `{"url":"https://old.example.test/path"}`, "--format=json"); err != nil {
		t.Fatal(err)
	}
	guidBefore := &boundedOutput{limit: 4096}
	if err := m.runAddressWP(rec, []string{"post", "get", "1", "--field=guid"}, guidBefore); err != nil {
		t.Fatal(err)
	}
	updated, err := m.UpdateWordPressAddress(rec.Slug, rec.URL, "https://new.example.test")
	if err != nil || updated.URL != "https://new.example.test" {
		t.Fatalf("update real WordPress address: %#v %v", updated, err)
	}
	if _, err := m.UpdateWordPressAddress(rec.Slug, rec.URL, updated.URL); err != nil {
		t.Fatalf("retry address update: %v", err)
	}
	out := &boundedOutput{limit: 4096}
	if err := m.runAddressWP(rec, []string{"option", "get", "aeris_smoke", "--format=json"}, out); err != nil {
		t.Fatal(err)
	}
	var value map[string]string
	if err := json.Unmarshal(out.buffer.Bytes(), &value); err != nil || value["url"] != "https://new.example.test/path" {
		t.Fatalf("serialized option was not migrated: %v", err)
	}
	guidAfter := &boundedOutput{limit: 4096}
	if err := m.runAddressWP(rec, []string{"post", "get", "1", "--field=guid"}, guidAfter); err != nil ||
		strings.TrimSpace(guidAfter.buffer.String()) != strings.TrimSpace(guidBefore.buffer.String()) {
		t.Fatalf("post GUID changed: %v", err)
	}
	files, err := os.ReadDir(filepath.Join(m.root, rec.Slug, "address-backups"))
	if err != nil || len(files) != 1 {
		t.Fatalf("database backup was not retained: %v", err)
	}
}
