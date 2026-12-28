package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

func TestDistributedSyncAcrossAuthenticatedWorkerHTTP(t *testing.T) {
	bin := t.TempDir()
	engine := `#!/bin/sh
case "$*" in
  "info "*) printf '{"NCPU":128,"MemTotal":274877906944,"MemoryLimit":true,"CpuCfsQuota":true}\n' ;;
  *table_prefix*) printf 'wp_\n' ;;
  *mariadb-dump*) printf 'CREATE TABLE wp_posts (ID bigint);\n' ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(engine), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AERIS_SITE_HEALTH_MODE", "container")
	t.Setenv("AERIS_HOST_CPU_MILLIS", "100000")
	t.Setenv("AERIS_HOST_MEMORY_MB", "100000")
	templates, err := filepath.Abs("../../deploy")
	if err != nil {
		t.Fatal(err)
	}
	type endpoint struct {
		server *httptest.Server
		root   string
		slug   string
		token  string
	}
	newEndpoint := func(slug, environment, token string) endpoint {
		t.Helper()
		root := filepath.Join(t.TempDir(), "worker")
		manager, err := sites.NewManager(context.Background(), root, templates, "docker")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := manager.Close(); err != nil {
				t.Error(err)
			}
		})
		content := filepath.Join(root, slug, "files", "public", "wp-content")
		for _, path := range []string{"themes/theme", "plugins", "uploads"} {
			if err := os.MkdirAll(filepath.Join(content, path), 0700); err != nil {
				t.Fatal(err)
			}
		}
		record := map[string]any{
			"slug": slug, "application": "meros", "theme_slug": "theme", "environment": environment, "status": "ready",
			"url": "https://" + slug + ".example.test", "port": 18080,
			"resources": sites.DefaultAllocation(environment), "project": "aeris-" + slug + "-123456abcdef",
			"db_password": "test-db-password", "root_password": "test-root-password",
		}
		data, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, slug, "site.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(NewHandler(token, manager))
		t.Cleanup(server.Close)
		return endpoint{server, root, slug, token}
	}
	source := newEndpoint("source", "staging", "source-token")
	destination := newEndpoint("destination", "production", "destination-token")
	sourceTheme := filepath.Join(source.root, source.slug, "files", "public", "wp-content", "themes", "theme")
	destinationTheme := filepath.Join(destination.root, destination.slug, "files", "public", "wp-content", "themes", "theme")
	if err := os.WriteFile(filepath.Join(sourceTheme, "marker.txt"), []byte("source theme"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destinationTheme, ".env"), []byte("destination secret"), 0600); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	request := func(ep endpoint, method, path string, body io.Reader, headers map[string]string) []byte {
		t.Helper()
		req, err := http.NewRequest(method, ep.server.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+ep.token)
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
			t.Fatalf("%s %s: %d %q %v", method, path, resp.StatusCode, data, err)
		}
		return data
	}
	post := func(ep endpoint, path string, payload any, result any) {
		t.Helper()
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		response := request(ep, "POST", path, bytes.NewReader(data), nil)
		if err := json.Unmarshal(response, result); err != nil {
			t.Fatal(err)
		}
	}
	for _, ep := range []endpoint{source, destination} {
		var capabilities map[string]any
		if err := json.Unmarshal(request(ep, "GET", "/v1/worker", nil, nil), &capabilities); err != nil ||
			capabilities["distributed_sync_supported"] != true || capabilities["theme_seed_supported"] != true ||
			capabilities["theme_seed_group_supported"] != true {
			t.Fatalf("worker capability = %#v (%v)", capabilities, err)
		}
	}
	id := "12345678-1234-4234-8234-123456789abc"
	backupID := "52345678-1234-4234-8234-123456789abc"
	sourceFence := sites.DistributedSyncFenceRequest{OperationID: id, Role: "source", Source: "staging", Destination: "production",
		SourceSlug: source.slug, DestinationSlug: destination.slug, Selection: sites.EnvironmentSyncSelection{Theme: true}}
	destinationFence := sourceFence
	destinationFence.Role = "destination"
	base := func(ep endpoint) string { return "/v1/sites/" + ep.slug + "/distributed-sync/" }
	var fenceStatus sites.DistributedSyncFenceStatus
	post(source, base(source)+"fence", sourceFence, &fenceStatus)
	post(destination, base(destination)+"fence", destinationFence, &fenceStatus)
	var backup sites.BackupStatus
	post(destination, base(destination)+"safety-backup", map[string]any{"fence": destinationFence, "backup_id": backupID}, &backup)
	deadline := time.Now().Add(10 * time.Second)
	for backup.State != "succeeded" {
		if backup.State == "failed" || time.Now().After(deadline) {
			t.Fatalf("safety backup: %#v", backup)
		}
		time.Sleep(10 * time.Millisecond)
		data := request(destination, "GET", "/v1/sites/"+destination.slug+"/backups/"+backupID, nil, nil)
		if err := json.Unmarshal(data, &backup); err != nil {
			t.Fatal(err)
		}
	}
	var status sites.DistributedSyncExportStatus
	post(source, base(source)+"export", sourceFence, &status)
	for status.Phase != "exported" {
		if status.State == "failed" || time.Now().After(deadline) {
			t.Fatalf("source export: %#v", status)
		}
		time.Sleep(10 * time.Millisecond)
		post(source, base(source)+"status", sourceFence, &status)
	}
	bundle := request(source, "GET", base(source)+id+"/bundle", nil, nil)
	digest := sha256.Sum256(bundle)
	if int64(len(bundle)) != status.Size || hex.EncodeToString(digest[:]) != status.SHA256 {
		t.Fatal("source bundle did not match its receipt")
	}
	request(destination, "PUT", base(destination)+id+"/bundle", bytes.NewReader(bundle),
		map[string]string{"X-Backup-Size": fmt.Sprint(status.Size), "X-Backup-SHA256": status.SHA256})
	post(destination, base(destination)+"import", destinationFence, &status)
	for status.State != "succeeded" {
		if status.State == "failed" || time.Now().After(deadline) {
			t.Fatalf("destination import: %#v", status)
		}
		time.Sleep(10 * time.Millisecond)
		post(destination, base(destination)+"status", destinationFence, &status)
	}
	marker, err := os.ReadFile(filepath.Join(destinationTheme, "marker.txt"))
	if err != nil || string(marker) != "source theme" {
		t.Fatalf("destination theme = %q, %v", marker, err)
	}
	protected, err := os.ReadFile(filepath.Join(destinationTheme, ".env"))
	if err != nil || string(protected) != "destination secret" {
		t.Fatalf("protected destination file = %q, %v", protected, err)
	}
	for _, entry := range []struct {
		endpoint endpoint
		fence    sites.DistributedSyncFenceRequest
	}{{destination, destinationFence}, {source, sourceFence}} {
		post(entry.endpoint, base(entry.endpoint)+"release", map[string]any{"fence": entry.fence}, &fenceStatus)
		if fenceStatus.State != "released" {
			t.Fatalf("release: %#v", fenceStatus)
		}
	}

	id = "22345678-1234-4234-8234-123456789abc"
	sourceFence.OperationID = id
	sourceFence.DestinationSlug = "fresh"
	if err := os.WriteFile(filepath.Join(sourceTheme, ".env"), []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	post(source, base(source)+"fence", sourceFence, &fenceStatus)
	unauthorized, err := http.Post(source.server.URL+base(source)+"seed-export", "application/json", bytes.NewReader([]byte("{}")))
	if err != nil {
		t.Fatal(err)
	}
	unauthorized.Body.Close()
	if unauthorized.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthorized seed export returned %d", unauthorized.StatusCode)
	}
	post(source, base(source)+"seed-export", sourceFence, &status)
	deadline = time.Now().Add(10 * time.Second)
	for status.Phase != "exported" {
		if status.State == "failed" || time.Now().After(deadline) {
			t.Fatalf("theme seed export: %#v", status)
		}
		time.Sleep(10 * time.Millisecond)
		post(source, base(source)+"status", sourceFence, &status)
	}
	bundle = request(source, "GET", base(source)+id+"/bundle", nil, nil)
	digest = sha256.Sum256(bundle)
	if int64(len(bundle)) != status.Size || hex.EncodeToString(digest[:]) != status.SHA256 {
		t.Fatal("theme seed bundle did not match its receipt")
	}
	request(destination, "PUT", "/v1/restores/"+id+"/bundle", bytes.NewReader(bundle),
		map[string]string{"X-Backup-Size": fmt.Sprint(status.Size), "X-Backup-SHA256": status.SHA256})
	allocation := sites.DefaultAllocation("production")
	var fresh sites.Site
	post(destination, "/v1/sites", sites.Request{
		Application: "meros",
		Slug:        "fresh", ThemeSlug: "theme", Environment: "production", Title: "Fresh", AutoPort: true,
		AdminUser: "admin", AdminEmail: "admin@example.test", AdminPassword: "fresh-password-123",
		Source: "seed", ThemeSeed: &sites.ThemeSeedRequest{OperationID: id, Size: status.Size,
			SHA256: status.SHA256, Source: sites.RestoreExternalSource{SiteSlug: source.slug, Environment: "staging"}},
		Resources: &allocation,
	}, &fresh)
	if fresh.Slug != "fresh" || fresh.SourceSiteSlug != "" || fresh.ThemeSlug != "theme" {
		t.Fatalf("fresh standalone site: %#v", fresh)
	}
	marker, err = os.ReadFile(filepath.Join(destination.root, "fresh", "setup-source", "marker.txt"))
	if err != nil || string(marker) != "source theme" {
		t.Fatalf("fresh seed theme = %q, %v", marker, err)
	}
	if _, err := os.Lstat(filepath.Join(destination.root, "fresh", "setup-source", ".env")); !os.IsNotExist(err) {
		t.Fatalf("fresh seed copied excluded environment file: %v", err)
	}
	metadata, err := os.ReadFile(filepath.Join(destination.root, "fresh", "site.json"))
	if err != nil || bytes.Contains(metadata, []byte("fresh-password-123")) {
		t.Fatal("fresh administrator password was persisted")
	}
	post(source, base(source)+"release", map[string]any{"fence": sourceFence}, &fenceStatus)
	if fenceStatus.State != "released" {
		t.Fatalf("theme seed fence release: %#v", fenceStatus)
	}
	request(destination, "DELETE", "/v1/restores/"+id+"/bundle", nil, nil)
}
