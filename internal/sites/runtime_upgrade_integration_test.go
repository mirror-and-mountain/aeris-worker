package sites

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/runtimerelease"
)

type runtimeSmokeRunner struct {
	dockerfile, image, devImage, setupImage, targetDB string
	releaseReference                                  string
	releaseArchive                                    []byte
	failTarget                                        bool
	perIdentityImages                                 bool
}

func (r *runtimeSmokeRunner) environment(env []string) []string {
	result := append([]string(nil), env...)
	image, devImage, setupImage := r.image, r.devImage, r.setupImage
	if r.perIdentityImages {
		var uid, gid string
		for _, value := range result {
			if strings.HasPrefix(value, "SITE_UID=") {
				uid = strings.TrimPrefix(value, "SITE_UID=")
			} else if strings.HasPrefix(value, "SITE_GID=") {
				gid = strings.TrimPrefix(value, "SITE_GID=")
			}
		}
		image += ":" + uid + "-" + gid
		devImage += ":" + uid + "-" + gid
		setupImage += ":" + uid + "-" + gid
	}
	for i, value := range result {
		switch {
		case strings.HasPrefix(value, "AERIS_RUNTIME_DOCKERFILE="):
			result[i] = "AERIS_RUNTIME_DOCKERFILE=" + r.dockerfile
		case strings.HasPrefix(value, "AERIS_WORDPRESS_IMAGE="):
			result[i] = "AERIS_WORDPRESS_IMAGE=" + image
		case strings.HasPrefix(value, "AERIS_DEV_TOOLS_IMAGE="):
			result[i] = "AERIS_DEV_TOOLS_IMAGE=" + devImage
		case strings.HasPrefix(value, "AERIS_SETUP_IMAGE=") && r.setupImage != "":
			result[i] = "AERIS_SETUP_IMAGE=" + setupImage
		}
	}
	return result
}

func (r *runtimeSmokeRunner) Run(ctx context.Context, engine string, args, env []string, out io.Writer) error {
	if r.failTarget && contains(env, "AERIS_MARIADB_IMAGE="+r.targetDB) && contains(args, "--build") && contains(args, "up") {
		return fmt.Errorf("simulated failure after the target database import")
	}
	return (commandRunner{}).Run(ctx, engine, args, r.environment(env), out)
}

func (r *runtimeSmokeRunner) RunSplit(ctx context.Context, engine string, args, env []string, out, errOut io.Writer) error {
	if len(args) == 2 && args[0] == "pull" && args[1] == r.releaseReference {
		return nil
	}
	if len(args) == 3 && args[0] == "image" && args[1] == "save" && args[2] == r.releaseReference {
		_, err := out.Write(r.releaseArchive)
		return err
	}
	return (commandRunner{}).RunSplit(ctx, engine, args, r.environment(env), out, errOut)
}

func (r *runtimeSmokeRunner) RunInput(ctx context.Context, engine string, args, env []string, input io.Reader, out io.Writer) error {
	return (commandRunner{}).RunInput(ctx, engine, args, r.environment(env), input, out)
}

func (r *runtimeSmokeRunner) RunInputSplit(ctx context.Context, engine string, args, env []string, input io.Reader, out, errOut io.Writer) error {
	return (commandRunner{}).RunInputSplit(ctx, engine, args, r.environment(env), input, out, errOut)
}

// This exercises actual MariaDB images in one randomly named disposable project.
func TestDockerRuntimeUpgradeSmoke(t *testing.T) {
	if os.Getenv("AERIS_DOCKER_RUNTIME_SMOKE") != "1" {
		t.Skip("set AERIS_DOCKER_RUNTIME_SMOKE=1 for disposable MariaDB migration integration")
	}
	t.Setenv("AERIS_SITE_UID", "33")
	t.Setenv("AERIS_SITE_GID", "33")
	t.Setenv("AERIS_HOST_CPU_MILLIS", "")
	t.Setenv("AERIS_HOST_MEMORY_MB", "")
	identityMode := os.Getenv("AERIS_TEST_IDENTITY_UPGRADE") == "1"
	if identityMode {
		requireIdentityTestHost(t)
		t.Setenv("AERIS_SITE_ID_START", "540400")
		t.Setenv("AERIS_SITE_ID_END", "540400")
	}
	digest := func(image string) string {
		t.Helper()
		out, err := exec.Command("docker", "image", "inspect", "--format", "{{index .RepoDigests 0}}", image).Output()
		if err != nil {
			t.Fatalf("inspect required local image %s: %v", image, err)
		}
		_, value, ok := strings.Cut(strings.TrimSpace(string(out)), "@")
		if !ok {
			t.Fatalf("image %s has no immutable digest", image)
		}
		return "docker.io/library/mariadb@" + value
	}
	oldDB, newDB := digest("mariadb:10.11"), digest("mariadb:11.4")
	suffix, err := randomHex(6)
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	dockerfile := filepath.Join(workspace, "Dockerfile")
	dockerfileContent := "FROM aeris-site-runtime:33-33 AS runtime\nFROM aeris-site-dev-tools:33-33 AS development-tools\n"
	if identityMode {
		runtimeBase, devBase := os.Getenv("AERIS_DOCKER_IDENTITY_RUNTIME_IMAGE"), os.Getenv("AERIS_DOCKER_IDENTITY_DEV_IMAGE")
		if runtimeBase == "" {
			runtimeBase = "aeris-site-runtime:33-33"
		}
		if devBase == "" {
			devBase = "aeris-site-dev-tools:33-33"
		}
		for _, image := range []string{runtimeBase, devBase} {
			if err := exec.Command("docker", "image", "inspect", image).Run(); err != nil {
				t.Fatalf("identity upgrade smoke requires locally available image %s: %v", image, err)
			}
		}
		setup := "USER root\nARG WWW_UID\nARG WWW_GID\nRUN docker-php-serversideup-set-id www-data ${WWW_UID}:${WWW_GID} && docker-php-serversideup-set-file-permissions --owner ${WWW_UID}:${WWW_GID}\nUSER www-data\n"
		dockerfileContent = fmt.Sprintf("FROM %s AS runtime\n%sFROM %s AS development-tools\n%s", runtimeBase, setup, devBase, setup)
	}
	if err := os.WriteFile(dockerfile, []byte(dockerfileContent), 0600); err != nil {
		t.Fatal(err)
	}
	runner := &runtimeSmokeRunner{dockerfile: dockerfile, image: "aeris-runtime-smoke-" + suffix + ":runtime",
		devImage: "aeris-runtime-smoke-" + suffix + ":development", targetDB: newDB}
	if identityMode {
		runner.image, runner.devImage, runner.perIdentityImages = "aeris-runtime-smoke-"+suffix, "aeris-runtime-dev-smoke-"+suffix, true
	}
	templates := filepath.Join("..", "..", "deploy", "wordpress")
	m, err := newManager(context.Background(), filepath.Join(workspace, "state"), templates, "docker", runner)
	if err != nil {
		t.Fatal(err)
	}
	m.checkReady = m.waitForContainerSite
	m.hostBudget = ServiceLimit{CPUMillis: 1000000, MemoryMB: 1000000}
	t.Cleanup(func() {
		m.jobs.Wait()
		if rec, err := m.emergencyRecord("runtime-smoke"); err == nil {
			if err := m.runLifecycle(rec, []string{"down", "--volumes", "--remove-orphans"}); err != nil {
				t.Errorf("cleanup disposable project %s: %v", rec.Project, err)
			}
		}
		if err := m.Close(); err != nil {
			t.Error(err)
		}
		images := []string{runner.image, runner.devImage}
		if identityMode {
			images = []string{runner.image + ":540400-540400", runner.devImage + ":540400-540400"}
		}
		for _, image := range images {
			if err := exec.Command("docker", "image", "inspect", image).Run(); err == nil {
				if output, err := exec.Command("docker", "image", "rm", image).CombinedOutput(); err != nil {
					t.Errorf("remove disposable image %s: %v: %s", image, err, output)
				}
			}
		}
	})
	templateNames := []string{"Dockerfile", "compose.yaml", "compose.dev.yaml", "compose.setup.yaml",
		"compose.ssh.yaml", "compose.editor.yaml", "compose.sync.yaml", "compose.seed.yaml", "compose.ssh.sync.yaml",
		"compose.dns.yaml", "compose.dns.base.yaml", "compose.dns.dev.yaml", "compose.dns.setup.yaml",
		"compose.dns.ssh.yaml", "compose.dns.editor.yaml"}
	snapshot := func(character, version, series, database string) runtimerelease.Snapshot {
		t.Helper()
		fakeDigest := "sha256:" + strings.Repeat(character, 64)
		manifest := runtimerelease.Manifest{SchemaVersion: 1, Version: version, SourceCommit: strings.Repeat("b", 40),
			SiteUID: 33, SiteGID: 33, MariaDBSeries: series, Images: map[string]string{"mariadb": database}}
		for _, name := range []string{"runtime", "development-tools", "setup", "ssh", "editor"} {
			manifest.Images[name] = "ghcr.io/mirror-and-mountain/aeris-worker-" + name + "@" + fakeDigest
		}
		files := map[string]runtimerelease.File{}
		for _, name := range templateNames {
			data, err := os.ReadFile(filepath.Join(templates, name))
			if err != nil {
				t.Fatal(err)
			}
			files[name] = runtimerelease.File{Data: data, Mode: 0600}
		}
		retained, err := runtimerelease.Retain(m.root, "ghcr.io/mirror-and-mountain/aeris-worker-release@"+fakeDigest,
			runtimerelease.Bundle{Manifest: manifest, Templates: files})
		if err != nil {
			t.Fatal(err)
		}
		return retained
	}
	source, target := snapshot("a", "v1.0.0", "10.11", oldDB), snapshot("c", "v2.0.0", "11.4", newDB)
	buildArchive := func() []byte {
		t.Helper()
		write := func(writer *tar.Writer, name string, data []byte) {
			t.Helper()
			if err := writer.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(data))}); err != nil {
				t.Fatal(err)
			}
			if _, err := writer.Write(data); err != nil {
				t.Fatal(err)
			}
		}
		var layer bytes.Buffer
		layerWriter := tar.NewWriter(&layer)
		manifest, err := json.Marshal(target.Manifest)
		if err != nil {
			t.Fatal(err)
		}
		write(layerWriter, "runtime-release.json", manifest)
		for _, name := range templateNames {
			data, err := os.ReadFile(filepath.Join(templates, name))
			if err != nil {
				t.Fatal(err)
			}
			write(layerWriter, "templates/"+name, data)
		}
		if err := layerWriter.Close(); err != nil {
			t.Fatal(err)
		}
		var archive bytes.Buffer
		archiveWriter := tar.NewWriter(&archive)
		write(archiveWriter, "manifest.json", []byte(`[{"Config":"config.json","Layers":["layer.tar"]}]`))
		write(archiveWriter, "layer.tar", layer.Bytes())
		if err := archiveWriter.Close(); err != nil {
			t.Fatal(err)
		}
		return archive.Bytes()
	}
	runner.releaseReference, runner.releaseArchive = target.Reference, buildArchive()
	allocation := DefaultAllocation("production")
	m.mu.Lock()
	rec, err := m.reserveRestoreSite("runtime-smoke", RestoreCreate{ThemeSlug: "theme", Environment: "production",
		Title: "Runtime smoke", Resources: &allocation}, nil)
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	uid, gid := m.runtimeIDs(rec)
	rec.Runtime = &runtimeBinding{Release: source, SiteUID: uid, SiteGID: gid}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := m.runLifecycleContext(m.ctx, rec, []string{"up", "-d", "--wait", "mariadb"}); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	run := func(rec record, args ...string) string {
		t.Helper()
		output.Reset()
		if err := m.restoreCommand(rec, args, nil, &output); err != nil {
			var logs bytes.Buffer
			_ = m.restoreCommand(rec, []string{"logs", "--tail", "60", "wordpress"}, nil, &logs)
			t.Logf("disposable WordPress logs: %s", logs.String())
			t.Fatalf("disposable runtime command failed: %v: %s", err, output.String())
		}
		return output.String()
	}
	run(rec, m.siteFilesOwnershipArgs(rec, "/var/www/html", true)...)
	assertIdentity := func(current record) {
		t.Helper()
		if !identityMode {
			return
		}
		if current.Identity == nil || current.Runtime == nil {
			t.Fatal("runtime upgrade lost the environment identity")
		}
		id := strconv.FormatUint(uint64(current.Identity.ID), 10)
		if current.Runtime.SiteUID != id || current.Runtime.SiteGID != id {
			t.Fatal("runtime upgrade changed the environment identity")
		}
		info, err := os.Stat(filepath.Join(m.root, current.Slug, "files"))
		if err != nil {
			t.Fatal(err)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != current.Identity.ID || stat.Gid != current.Identity.ID || info.Mode().Perm() != 0700 {
			t.Fatal("runtime upgrade changed site file ownership")
		}
	}
	assertIdentity(rec)
	wp := func(rec record, args ...string) string {
		t.Helper()
		base := []string{"run", "--rm", "--no-deps", "--entrypoint", "wp", "wordpress", "--path=/var/www/html/public", "--skip-plugins", "--skip-themes"}
		return run(rec, append(base, args...)...)
	}
	databaseVersion := func(rec record) string {
		t.Helper()
		return run(rec, "exec", "-T", "mariadb", "sh", "-c",
			`export MYSQL_PWD="$MARIADB_PASSWORD"; exec mariadb --skip-ssl --host=127.0.0.1 --user="$MARIADB_USER" --batch --skip-column-names -e 'SELECT VERSION()'`)
	}
	wp(rec, "core", "download")
	config := fmt.Sprintf("<?php\ndefine('DB_NAME', 'wordpress');\ndefine('DB_USER', 'wordpress');\ndefine('DB_PASSWORD', '%s');\ndefine('DB_HOST', 'mariadb');\ndefine('WP_DEBUG', false);\n$table_prefix = 'wp_';\n/* That's all, stop editing! Happy publishing. */\nif (!defined('ABSPATH')) define('ABSPATH', __DIR__ . '/');\nrequire_once ABSPATH . 'wp-settings.php';\n", rec.DBPassword)
	if err := os.WriteFile(filepath.Join(m.root, rec.Slug, "files", "public", "wp-config.php"), []byte(config), 0644); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(m.root, rec.Slug, "files", "public", "runtime-smoke.txt")
	if err := os.WriteFile(sentinel, []byte("before-upgrade"), 0644); err != nil {
		t.Fatal(err)
	}
	run(rec, m.siteFilesOwnershipArgs(rec, "/var/www/html", false)...)
	wp(rec, "core", "install", "--url="+rec.URL, "--title=Runtime", "--admin_user=admin", "--admin_password=disposable-test-password", "--admin_email=admin@example.test", "--skip-email")
	wp(rec, "option", "update", "runtime_smoke", "before-upgrade")
	if err := m.runLifecycleContext(m.ctx, rec, []string{"up", "-d", "--build"}); err != nil {
		t.Fatal(err)
	}
	run(rec, "exec", "-T", "wordpress", "wp", "--path=/var/www/html/public", "--skip-plugins", "--skip-themes", "config", "get", "table_prefix", "--type=variable")
	if err := m.checkReady(context.Background(), rec); err != nil {
		var logs bytes.Buffer
		logErr := m.restoreCommand(rec, []string{"logs", "--tail", "60", "wordpress"}, nil, &logs)
		t.Fatalf("%v; WordPress logs (%v): %s", err, logErr, logs.String())
	}
	if version := databaseVersion(rec); !strings.HasPrefix(strings.TrimSpace(version), "10.11.") {
		t.Fatalf("unexpected source database version: %s", version)
	}
	rec.Status = "ready"
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	runUpgrade := func(id string, fail bool) runtimeUpgradeJournal {
		t.Helper()
		runner.failTarget = fail
		status, err := m.StartRuntimeUpgrade(context.Background(), rec.Slug, id, target.Reference, target.Manifest.Version)
		if err != nil || status.State != "queued" {
			t.Fatalf("admit disposable upgrade: %+v %v", status, err)
		}
		m.jobs.Wait()
		j, err := m.readRuntimeUpgrade(rec.Slug, id)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	first := runUpgrade("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", true)
	status, err := m.RuntimeUpgrade(rec.Slug, first.OperationID)
	if err != nil || status.State != "failed" {
		t.Fatalf("injected post-import failure was not fenced: %+v %v", status, err)
	}
	failed, err := m.lifecycleRecord(rec.Slug)
	if err != nil || failed.DatabaseDirectory != first.DatabaseDirectory || failed.Runtime.Release.Reference != target.Reference {
		t.Fatalf("failure did not retain the imported target binding: %+v %v", failed.Site, err)
	}
	assertIdentity(failed)
	if err := os.WriteFile(sentinel, []byte("after-backup"), 0644); err != nil {
		t.Fatal(err)
	}
	runner.failTarget = false
	if _, err := m.RecoverRuntimeUpgrade(rec.Slug, first.OperationID, "bbbbbbbb-cccc-4ddd-8eee-ffffffffffff", true); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	recovered, err := m.lifecycleRecord(rec.Slug)
	if err != nil || recovered.Runtime.Release.Reference != source.Reference || recovered.Status != "ready" ||
		!strings.Contains(wp(recovered, "option", "get", "runtime_smoke"), "before-upgrade") {
		t.Fatalf("recovery did not restore the source database: %+v %v", recovered.Site, err)
	}
	if recovered.DatabaseDirectory == "" || recovered.DatabaseDirectory == failed.DatabaseDirectory ||
		!strings.HasPrefix(strings.TrimSpace(databaseVersion(recovered)), "10.11.") {
		t.Fatal("recovery did not create a fresh MariaDB 10.11 database")
	}
	assertIdentity(recovered)
	restored, err := os.ReadFile(sentinel)
	if err != nil || string(restored) != "before-upgrade" {
		t.Fatalf("recovery did not restore the backed-up site files: %q %v", restored, err)
	}
	second := runUpgrade("cccccccc-dddd-4eee-8fff-aaaaaaaaaaaa", false)
	status, err = m.RuntimeUpgrade(rec.Slug, second.OperationID)
	upgraded, readErr := m.lifecycleRecord(rec.Slug)
	if err != nil || readErr != nil || status.State != "succeeded" || upgraded.Runtime.Release.Reference != target.Reference ||
		upgraded.DatabaseDirectory != second.DatabaseDirectory || upgraded.DatabaseDirectory == recovered.DatabaseDirectory ||
		!strings.HasPrefix(strings.TrimSpace(databaseVersion(upgraded)), "11.4.") ||
		!strings.Contains(wp(upgraded, "option", "get", "runtime_smoke"), "before-upgrade") {
		t.Fatalf("upgrade did not import the source database: %+v %+v %v %v", status, upgraded.Site, err, readErr)
	}
	assertIdentity(upgraded)
	if err := exec.Command("docker", "volume", "inspect", rec.Project+"_mariadb_data").Run(); err != nil {
		t.Fatalf("original database volume was not retained: %v", err)
	}
}
