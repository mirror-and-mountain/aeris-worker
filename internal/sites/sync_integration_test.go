package sites

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type syncSmokeRunner struct {
	commandRunner
	sshOutput bytes.Buffer
}

func (r *syncSmokeRunner) Run(ctx context.Context, engine string, args, env []string, output io.Writer) error {
	if engine == "ssh" {
		output = io.MultiWriter(output, &r.sshOutput)
	}
	return r.commandRunner.Run(ctx, engine, args, env, output)
}

func TestDockerManagedGroupSmoke(t *testing.T) {
	if os.Getenv("AERIS_DOCKER_SYNC_SMOKE") != "1" {
		t.Skip("set AERIS_DOCKER_SYNC_SMOKE=1 for disposable Docker integration")
	}
	framework := os.Getenv("AERIS_DOCKER_FRAMEWORK_SOURCE")
	if framework == "" {
		t.Fatal("set AERIS_DOCKER_FRAMEWORK_SOURCE to the actual meros-framework source")
	}
	t.Setenv("AERIS_SITE_UID", "33")
	t.Setenv("AERIS_SITE_GID", "33")
	t.Setenv("AERIS_SSH_BIND_ADDRESS", "127.0.0.1")
	templates, err := filepath.Abs("../../deploy/wordpress")
	if err != nil {
		t.Fatal(err)
	}
	scratch, err := os.MkdirTemp(".", ".docker-sync-smoke-")
	if err != nil {
		t.Fatal(err)
	}
	scratch, err = filepath.Abs(scratch)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	runner := &syncSmokeRunner{}
	m, err := newManager(ctx, filepath.Join(scratch, "worker"), templates, "docker", runner)
	if err != nil {
		_ = os.RemoveAll(scratch)
		t.Fatal(err)
	}
	var records []record
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cleanupCancel()
		m.ctx = cleanupCtx
		for i := len(records) - 1; i >= 0; i-- {
			rec, err := m.readRecord(records[i].Slug)
			if err != nil {
				rec = records[i]
			}
			if err := m.runLifecycle(rec, []string{"down", "--volumes", "--remove-orphans"}); err != nil {
				t.Errorf("cleanup project %s: %v", rec.Project, err)
			}
		}
		if len(records) != 0 {
			root, err := m.readRecord(records[0].Slug)
			if err == nil && root.SyncNetwork != "" {
				if err := m.removeSyncNetwork(root); err != nil {
					t.Errorf("cleanup sync network: %v", err)
				}
			}
		}
		if err := os.RemoveAll(scratch); err != nil {
			t.Errorf("cleanup disposable files: %v", err)
		}
	})
	for _, spec := range []struct{ slug, env, source string }{
		{"smoke-root", "development", ""}, {"smoke-stage", "staging", "smoke-root"},
	} {
		suffix, err := randomHex(6)
		if err != nil {
			t.Fatal(err)
		}
		port, err := choosePort(nil)
		if err != nil {
			t.Fatal(err)
		}
		rec := record{Site: Site{Slug: spec.slug, ThemeSlug: "theme", Environment: spec.env, SourceSiteSlug: spec.source, Port: port, URL: "http://" + spec.slug + ".example.test", Status: "ready"},
			Project: "aeris-" + spec.slug + "-" + suffix, DBPassword: "disposable-db-password", RootPassword: "disposable-root-password"}
		dir := filepath.Join(m.root, rec.Slug, "files", "public")
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{filepath.Dir(dir), dir} {
			if err := os.Chmod(path, 0777); err != nil {
				t.Fatal(err)
			}
		}
		if err := m.writeRecord(rec); err != nil {
			t.Fatal(err)
		}
		records = append(records, rec)
		if err := m.runLifecycle(rec, []string{"up", "-d", "--wait", "mariadb"}); err != nil {
			t.Fatalf("start disposable database: %v", err)
		}
	}
	status, err := m.ConfigureEnvironments("smoke-root", EnvironmentConfigRequest{SyncTemplates: json.RawMessage(`{"development_to_staging":{"theme":true}}`)})
	if err != nil || !status.Configured {
		t.Fatalf("configure group: %#v %v", status, err)
	}
	assertDisabled := func() {
		t.Helper()
		for _, initial := range records {
			status, err := m.SSHStatus(initial.Slug)
			if err != nil || status.Enabled {
				t.Fatalf("SSH not disabled: %#v %v", status, err)
			}
			var output bytes.Buffer
			args := []string{"ps", "-aq", "--filter", "label=com.docker.compose.project=" + initial.Project, "--filter", "label=com.docker.compose.service=ssh"}
			if err := runner.Run(ctx, "docker", args, os.Environ(), &output); err != nil || strings.TrimSpace(output.String()) != "" {
				t.Fatalf("disabled SSH container remains for %s: %s %v", initial.Slug, output.String(), err)
			}
		}
	}
	assertDisabled()
	for _, initial := range records {
		rec, err := m.readRecord(initial.Slug)
		if err != nil {
			t.Fatal(err)
		}
		script := `set -eu
wp core download --path=/var/www/html/public --quiet
wp config create --path=/var/www/html/public --dbname=wordpress --dbuser=wordpress --dbpass=disposable-db-password --dbhost=mariadb --quiet
wp core install --path=/var/www/html/public --url="$1" --title=Smoke --admin_user=smoke --admin_email=smoke@example.test --admin_password=disposable-admin-password --skip-email --quiet
`
		args := []string{"compose", "-p", rec.Project, "-f", filepath.Join(templates, "compose.yaml"), "-f", filepath.Join(templates, "compose.dev.yaml"), "-f", filepath.Join(templates, "compose.sync.yaml"),
			"exec", "-T", "dev-tools", "sh", "-c", script, "smoke-install", rec.URL}
		var output bytes.Buffer
		if err := runner.Run(ctx, "docker", args, m.environment(rec, Request{}), &output); err != nil {
			t.Fatalf("install disposable WordPress: %v: %s", err, output.String())
		}
		theme := filepath.Join(m.root, rec.Slug, "files", "public", "wp-content", "themes", "theme")
		source := filepath.Join(framework, "src", "scripts")
		if err := filepath.WalkDir(source, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			relative, err := filepath.Rel(source, path)
			if err != nil {
				return err
			}
			target := filepath.Join(theme, "framework-scripts", relative)
			if entry.IsDir() {
				return os.MkdirAll(target, 0755)
			}
			if !entry.Type().IsRegular() {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return os.WriteFile(target, data, 0644)
		}); err != nil {
			t.Fatal(err)
		}
		functions := `<?php
if (defined('WP_CLI') && WP_CLI) {
    foreach (['ManagedEnvironmentConfig', 'ManagedEnvironmentSync', 'EnvironmentCommands'] as $name) {
        require_once __DIR__ . '/framework-scripts/' . $name . '.php';
    }
    WP_CLI::add_command('meros:env', new \MM\Meros\Scripts\EnvironmentCommands());
}
`
		for name, content := range map[string]string{"style.css": "/*\nTheme Name: Disposable sync smoke\n*/\n", "index.php": "<?php\n", "functions.php": functions, "sync-marker.txt": rec.Environment} {
			if err := os.WriteFile(filepath.Join(theme, name), []byte(content), 0644); err != nil {
				t.Fatal(err)
			}
		}
		args = []string{"compose", "-p", rec.Project, "-f", filepath.Join(templates, "compose.yaml"), "-f", filepath.Join(templates, "compose.dev.yaml"), "-f", filepath.Join(templates, "compose.sync.yaml"),
			"exec", "-T", "dev-tools", "wp", "--path=/var/www/html/public", "theme", "activate", "theme"}
		output.Reset()
		if err := runner.Run(ctx, "docker", args, m.environment(rec, Request{}), &output); err != nil {
			t.Fatalf("activate smoke theme: %v: %s", err, output.String())
		}
	}
	public, private := testAutomationIdentity(t)
	if _, err := m.ConfigureAutomationSSH("smoke-root", AutomationSSHRequest{PublicKey: public}); err != nil {
		t.Fatal(err)
	}
	req := syncRequest(private)
	if _, err := m.StartEnvironmentSync("smoke-root", req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	result, err := m.EnvironmentSyncStatus("smoke-root", req.OperationID)
	if err != nil || result.State != "succeeded" || !result.SSHRestored {
		t.Fatalf("actual automation first-hop/managed CLI: %#v %v; output: %s", result, err, runner.sshOutput.String())
	}
	marker, err := os.ReadFile(filepath.Join(m.root, "smoke-stage", "files", "public", "wp-content", "themes", "theme", "sync-marker.txt"))
	if err != nil || string(marker) != "development" {
		t.Fatalf("real framework transfer did not update staging: %q %v", marker, err)
	}
	assertDisabled()
	for _, suffix := range []string{".key", ".known_hosts"} {
		if _, err := os.Stat(m.syncOperationPath(req.OperationID, suffix)); !os.IsNotExist(err) {
			t.Fatalf("ephemeral identity artifact remains: %s (%v)", suffix, err)
		}
	}
	t.Log(fmt.Sprintf("verified automation first-hop, actual framework managed theme sync and temporary SSH restoration for %s -> %s", records[0].Project, records[1].Project))
}
