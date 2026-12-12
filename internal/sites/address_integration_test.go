package sites

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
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
	image := "aeris-address-smoke-" + suffix + ":test"
	devImage := "aeris-address-smoke-dev-" + suffix + ":test"
	setupImage := "aeris-address-smoke-setup-" + suffix + ":test"
	port, err := choosePort(nil)
	if err != nil {
		t.Fatal(err)
	}
	rec := record{Site: Site{Slug: "address-smoke", ThemeSlug: "theme", Environment: "development", Title: "Address smoke", Port: port, URL: "https://old.example.test", Status: "ready",
		Resources: DefaultAllocation("development")},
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
	imageBuilt := false
	devImageBuilt := false
	setupImageBuilt := false
	t.Cleanup(func() {
		if err := m.Purge(rec.Slug, rec.Slug); err != nil {
			t.Errorf("cleanup disposable address site: %v", err)
		}
		if err := m.Close(); err != nil {
			t.Error(err)
		}
		if imageBuilt {
			if output, err := exec.Command("docker", "image", "rm", image).CombinedOutput(); err != nil {
				t.Errorf("remove disposable runtime image: %v: %s", err, output)
			}
		}
		if devImageBuilt {
			if output, err := exec.Command("docker", "image", "rm", devImage).CombinedOutput(); err != nil {
				t.Errorf("remove disposable development image: %v: %s", err, output)
			}
		}
		if setupImageBuilt {
			if output, err := exec.Command("docker", "image", "rm", setupImage).CombinedOutput(); err != nil {
				t.Errorf("remove disposable setup image: %v: %s", err, output)
			}
		}
	})
	base := []string{"compose", "-p", rec.Project, "-f", filepath.Join(templates, "compose.yaml"),
		"-f", filepath.Join(templates, "compose.dev.yaml"), "-f", filepath.Join(templates, "compose.setup.yaml"),
		"--profile", "development", "--profile", "setup"}
	run := func(args ...string) error {
		command := append(append([]string{}, base...), args...)
		env := m.environment(rec, Request{AdminUser: "smoke", AdminEmail: "smoke@example.test", AdminPassword: "disposable-admin-password"})
		for i, value := range env {
			if strings.HasPrefix(value, "AERIS_WORDPRESS_IMAGE=") {
				env[i] = "AERIS_WORDPRESS_IMAGE=" + image
			} else if strings.HasPrefix(value, "AERIS_DEV_TOOLS_IMAGE=") {
				env[i] = "AERIS_DEV_TOOLS_IMAGE=" + devImage
			} else if strings.HasPrefix(value, "AERIS_SETUP_IMAGE=") {
				env[i] = "AERIS_SETUP_IMAGE=" + setupImage
			}
		}
		var output bytes.Buffer
		if err := m.runner.Run(m.ctx, m.engine, command, env, &output); err != nil {
			message := "docker compose " + strings.Join(args, " ") + ": " + err.Error() + ": " + strings.TrimSpace(output.String())
			for _, secret := range []string{rec.DBPassword, rec.RootPassword, "disposable-admin-password"} {
				message = strings.ReplaceAll(message, secret, "[redacted]")
			}
			return errors.New(message)
		}
		return nil
	}
	if err := run("build", "wordpress"); err != nil {
		t.Fatal(err)
	}
	imageBuilt = true
	if err := run(m.siteFilesOwnershipArgs(rec, "/var/www/html", false)...); err != nil {
		t.Fatalf("prepare site file ownership with restricted capabilities: %v", err)
	}
	if err := run("build", "dev-tools"); err != nil {
		t.Fatal(err)
	}
	devImageBuilt = true
	if err := run("build", "setup"); err != nil {
		t.Fatal(err)
	}
	setupImageBuilt = true
	if err := run("run", "--rm", "--no-deps", "--entrypoint", "sh", "setup", "-c",
		`test "$(awk '/^CapEff:/ {print $2}' /proc/self/status)" = 0000000000000000 && test "$(awk '/^CapBnd:/ {print $2}' /proc/self/status)" = 0000000000000000 && grep -Eq '^NoNewPrivs:[[:space:]]+1$' /proc/self/status && composer --version && wp --version`); err != nil {
		t.Fatalf("setup privilege restrictions or toolchain failed: %v", err)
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
	if err := run("up", "-d", "--no-deps", "dev-tools"); err != nil {
		t.Fatal(err)
	}
	for _, service := range []string{"wordpress", "dev-tools"} {
		if err := run("exec", "-T", service, "sh", "-c",
			`test "$(awk '/^CapEff:/ {print $2}' /proc/self/status)" = 0000000000000000 && test "$(awk '/^CapBnd:/ {print $2}' /proc/self/status)" = 0000000000000000 && grep -Eq '^NoNewPrivs:[[:space:]]+1$' /proc/self/status`); err != nil {
			t.Fatalf("%s privilege restrictions not applied: %v", service, err)
		}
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
	uploads := filepath.Join(dir, "wp-content", "uploads", "nested")
	if err := os.MkdirAll(uploads, 0755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"image.txt":     "ordinary upload",
		"probe.php":     `<?php echo "executed";`,
		"probe.PHP":     `<?php echo "executed";`,
		"probe.phtml":   `<?php echo "executed";`,
		"probe.php8":    `<?php echo "executed";`,
		"probe.phar":    `<?php echo "executed";`,
		"probe.php.txt": `<?php echo "executed";`,
		".htaccess":     "<FilesMatch \"\\.php$\">\nRequire all granted\n</FilesMatch>\n",
	} {
		if err := os.WriteFile(filepath.Join(uploads, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	for name, want := range map[string]int{
		"image.txt":       http.StatusOK,
		"probe.php":       http.StatusForbidden,
		"probe.PHP":       http.StatusForbidden,
		"probe.phtml":     http.StatusForbidden,
		"probe.php8":      http.StatusForbidden,
		"probe.phar":      http.StatusForbidden,
		"probe.php.txt":   http.StatusForbidden,
		"probe.php/extra": http.StatusForbidden,
	} {
		response, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/wp-content/uploads/nested/%s", port, name))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(io.LimitReader(response.Body, 4096))
		if closeErr := response.Body.Close(); err != nil || closeErr != nil {
			t.Fatalf("read upload %s: %v", name, errors.Join(err, closeErr))
		}
		if response.StatusCode != want || (name == "image.txt" && string(body) != "ordinary upload") {
			t.Errorf("upload %s: status = %d, want %d", name, response.StatusCode, want)
		}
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
