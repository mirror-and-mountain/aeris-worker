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

func TestDockerDistributedEnvironmentSyncSmoke(t *testing.T) {
	if os.Getenv("AERIS_DOCKER_DISTRIBUTED_SYNC_SMOKE") != "1" {
		t.Skip("set AERIS_DOCKER_DISTRIBUTED_SYNC_SMOKE=1 for disposable Docker integration")
	}
	t.Setenv("AERIS_SITE_UID", "33")
	t.Setenv("AERIS_SITE_GID", "33")
	t.Setenv("AERIS_HOST_CPU_MILLIS", "6500")
	t.Setenv("AERIS_HOST_MEMORY_MB", "6500")
	t.Setenv("AERIS_HOST_MAX_SITES", "2")
	templates, err := filepath.Abs("../../deploy/wordpress")
	if err != nil {
		t.Fatal(err)
	}
	scratch, err := os.MkdirTemp(".", ".docker-distributed-sync-")
	if err != nil {
		t.Fatal(err)
	}
	scratch, err = filepath.Abs(scratch)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	type endpoint struct {
		manager *Manager
		rec     record
	}
	var endpoints []endpoint
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cleanupCancel()
		for i := len(endpoints) - 1; i >= 0; i-- {
			ep := endpoints[i]
			ep.manager.ctx = cleanupCtx
			ep.manager.jobs.Wait()
			if err := ep.manager.runLifecycle(ep.rec, []string{"down", "--volumes", "--remove-orphans"}); err != nil {
				t.Errorf("cleanup disposable project %s: %v", ep.rec.Project, err)
			}
			if err := ep.manager.Close(); err != nil {
				t.Error(err)
			}
		}
		if err := os.RemoveAll(scratch); err != nil {
			t.Errorf("remove disposable sync data: %v", err)
		}
	})
	for _, spec := range []struct {
		slug, environment string
	}{
		{"distributed-source", "staging"},
		{"distributed-destination", "production"},
	} {
		m, err := newManager(ctx, filepath.Join(scratch, spec.slug), templates, "docker", commandRunner{})
		if err != nil {
			t.Fatal(err)
		}
		m.checkReady = func(context.Context, record) error { return nil }
		suffix, err := randomHex(6)
		if err != nil {
			m.Close()
			t.Fatal(err)
		}
		rec := record{
			Site: Site{Slug: spec.slug, ThemeSlug: "theme", Environment: spec.environment, Status: "ready",
				URL: "http://" + spec.slug + ".example.test", Resources: DefaultAllocation(spec.environment)},
			Project: "aeris-" + spec.slug + "-" + suffix, DBPassword: "disposable-db-password", RootPassword: "disposable-root-password",
		}
		public := filepath.Join(m.root, rec.Slug, "files", "public")
		if err := os.MkdirAll(public, 0777); err != nil {
			m.Close()
			t.Fatal(err)
		}
		if err := os.Chmod(public, 0777); err != nil {
			m.Close()
			t.Fatal(err)
		}
		if err := m.writeRecord(rec); err != nil {
			m.Close()
			t.Fatal(err)
		}
		endpoints = append(endpoints, endpoint{m, rec})
		if err := m.runLifecycle(rec, []string{"up", "-d", "--wait", "mariadb", "wordpress"}); err != nil {
			log, _ := os.ReadFile(filepath.Join(m.root, rec.Slug, "lifecycle.log"))
			t.Fatalf("start disposable services: %v\n%s", err, log)
		}
		script := `set -eu
wp core download --path=/var/www/html/public --quiet
wp config create --path=/var/www/html/public --dbname=wordpress --dbuser=wordpress --dbpass=disposable-db-password --dbhost=mariadb --quiet
wp core install --path=/var/www/html/public --url="$1" --title=Smoke --admin_user=smoke --admin_email=smoke@example.test --admin_password=disposable-admin-password --skip-email --quiet
`
		var output strings.Builder
		if err := m.runner.Run(ctx, m.engine, m.siteComposeArgs(rec, "exec", "-T", "wordpress", "sh", "-c", script, "distributed-sync-install", rec.URL), m.environment(rec, Request{}), &output); err != nil {
			t.Fatalf("install disposable WordPress site: %v: %s", err, output.String())
		}
		theme := filepath.Join(public, "wp-content", "themes", "theme")
		if err := os.MkdirAll(theme, 0777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(theme, "sync-marker.txt"), []byte(spec.slug), 0644); err != nil {
			t.Fatal(err)
		}
	}
	source, destination := endpoints[0], endpoints[1]
	wp := func(ep endpoint, arguments ...string) string {
		t.Helper()
		args := append([]string{"exec", "-T", "wordpress", "wp", "--path=/var/www/html/public"}, arguments...)
		var output strings.Builder
		if err := ep.manager.runner.Run(ctx, ep.manager.engine, ep.manager.siteComposeArgs(ep.rec, args...), ep.manager.environment(ep.rec, Request{}), &output); err != nil {
			t.Fatalf("run disposable WordPress command: %v: %s", err, output.String())
		}
		return strings.TrimSpace(output.String())
	}
	wp(source, "eval", `update_option("sync_serialized", ["url" => "http://distributed-source.example.test/selected"]);`)
	postID := wp(destination, "post", "create", "--post_title=Destination-only post", "--post_status=publish", "--porcelain")
	req := DistributedSyncFenceRequest{OperationID: "12345678-1234-4234-8234-123456789abc", Role: "source",
		Source: "staging", Destination: "production", SourceSlug: source.rec.Slug, DestinationSlug: destination.rec.Slug,
		Selection: EnvironmentSyncSelection{Theme: true, Tables: []string{"wp_options"}}}
	destinationReq := req
	destinationReq.Role = "destination"
	if _, err := source.manager.AcquireDistributedSyncFence(source.rec.Slug, req); err != nil {
		t.Fatal(err)
	}
	if _, err := destination.manager.AcquireDistributedSyncFence(destination.rec.Slug, destinationReq); err != nil {
		t.Fatal(err)
	}
	backupID := "52345678-1234-4234-8234-123456789abc"
	if _, err := destination.manager.StartDistributedSyncSafetyBackup(destination.rec.Slug, backupID, destinationReq); err != nil {
		t.Fatal(err)
	}
	destination.manager.jobs.Wait()
	if backupStatus, err := destination.manager.BackupStatus(destination.rec.Slug, backupID); err != nil || backupStatus.State != "succeeded" {
		t.Fatalf("destination safety backup: %#v %v", backupStatus, err)
	}
	if _, err := source.manager.ExportDistributedSync(source.rec.Slug, req); err != nil {
		t.Fatal(err)
	}
	source.manager.jobs.Wait()
	bundle, receipt, err := source.manager.OpenDistributedSyncBundle(source.rec.Slug, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := destination.manager.UploadDistributedSyncBundle(destination.rec.Slug, destinationReq, receipt.Size, receipt.SHA256, bundle); err != nil {
		bundle.Close()
		t.Fatal(err)
	}
	if err := bundle.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := destination.manager.StartDistributedSyncImport(destination.rec.Slug, destinationReq); err != nil {
		t.Fatal(err)
	}
	destination.manager.jobs.Wait()
	status, err := destination.manager.DistributedSyncStatus(destination.rec.Slug, destinationReq)
	if err != nil || status.State != "succeeded" {
		log, _ := os.ReadFile(filepath.Join(destination.manager.root, destination.rec.Slug, "sync.log"))
		t.Fatalf("distributed import: %#v %v\n%s", status, err, log)
	}
	if got := wp(destination, "post", "get", postID, "--field=post_title"); got != "Destination-only post" {
		t.Fatalf("unselected posts table changed: %q", got)
	}
	var value map[string]string
	if data := wp(destination, "option", "get", "sync_serialized", "--format=json"); json.Unmarshal([]byte(data), &value) != nil || value["url"] != destination.rec.URL+"/selected" {
		t.Fatalf("serialized URL was not rewritten: %s", data)
	}
	marker := filepath.Join(destination.manager.root, destination.rec.Slug, "files", "public", "wp-content", "themes", "theme", "sync-marker.txt")
	if data, err := os.ReadFile(marker); err != nil || string(data) != source.rec.Slug {
		t.Fatalf("selected theme not copied: %q (%v)", data, err)
	}
	for _, ep := range []endpoint{source, destination} {
		current, err := ep.manager.lifecycleRecord(ep.rec.Slug)
		if err != nil || current.Status != "ready" || current.URL != ep.rec.URL {
			t.Fatal(fmt.Sprintf("environment identity changed: %#v (%v)", current, err))
		}
	}
	if _, err := destination.manager.ReleaseDistributedSyncFence(destination.rec.Slug, destinationReq, false); err != nil {
		t.Fatal(err)
	}
	if _, err := source.manager.ReleaseDistributedSyncFence(source.rec.Slug, req, false); err != nil {
		t.Fatal(err)
	}
}
