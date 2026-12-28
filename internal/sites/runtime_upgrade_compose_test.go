package sites

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/runtimerelease"
)

type upgradeComposeRunner struct {
	fakeRunner
	config []byte
}

func (r *upgradeComposeRunner) RunSplit(_ context.Context, _ string, _, _ []string, output, _ io.Writer) error {
	_, err := output.Write(r.config)
	return err
}

func TestRuntimeUpgradeRequiresTheExactFreshDatabaseMount(t *testing.T) {
	runner := &upgradeComposeRunner{}
	m := newTestManager(t, runner)
	digest := "docker.io/library/mariadb@sha256:" + strings.Repeat("a", 64)
	rec := record{Site: Site{Application: "meros", Slug: "example"}, DatabaseDirectory: "database-runtime-" + strings.Repeat("a", 32),
		Runtime: &runtimeBinding{Release: runtimerelease.Snapshot{Manifest: runtimerelease.Manifest{Images: map[string]string{"mariadb": digest}}}}}
	directory := filepath.Join(m.root, rec.Slug, rec.DatabaseDirectory)
	resolver := filepath.Join(m.root, rec.Slug, "dns.resolv.conf")
	dbMount := map[string]any{"type": "bind", "source": directory, "target": "/var/lib/mysql"}
	dnsMount := map[string]any{"type": "bind", "source": resolver, "target": "/etc/resolv.conf", "read_only": true}
	for _, spec := range []struct {
		name    string
		image   string
		mounts  []map[string]any
		dns     bool
		allowed bool
	}{
		{"fresh database", digest, []map[string]any{dbMount}, false, true},
		{"managed DNS", digest, []map[string]any{dnsMount, dbMount}, true, true},
		{"wrong image", "mariadb:latest", []map[string]any{dbMount}, false, false},
		{"old directory", digest, []map[string]any{{"type": "bind", "source": filepath.Join(m.root, rec.Slug, "database"), "target": "/var/lib/mysql"}}, false, false},
		{"named volume", digest, []map[string]any{{"type": "volume", "source": directory, "target": "/var/lib/mysql"}}, false, false},
		{"read-only database", digest, []map[string]any{{"type": "bind", "source": directory, "target": "/var/lib/mysql", "read_only": true}}, false, false},
		{"additional mount", digest, []map[string]any{dbMount, {"type": "bind", "source": "/tmp", "target": "/other"}}, false, false},
		{"DNS disabled", digest, []map[string]any{dbMount, dnsMount}, false, false},
		{"missing DNS", digest, []map[string]any{dbMount}, true, false},
		{"writable DNS", digest, []map[string]any{dbMount, {"type": "bind", "source": resolver, "target": "/etc/resolv.conf"}}, true, false},
		{"wrong DNS source", digest, []map[string]any{dbMount, {"type": "bind", "source": "/tmp/resolv.conf", "target": "/etc/resolv.conf", "read_only": true}}, true, false},
		{"duplicate DNS", digest, []map[string]any{dbMount, dnsMount, dnsMount}, true, false},
		{"duplicate database", digest, []map[string]any{dbMount, dbMount, dnsMount}, true, false},
	} {
		t.Run(spec.name, func(t *testing.T) {
			rec.DNSProxyEnabled = spec.dns
			config := map[string]any{"services": map[string]any{databaseService: map[string]any{"image": spec.image, "volumes": spec.mounts}}}
			var err error
			runner.config, err = json.Marshal(config)
			if err != nil {
				t.Fatal(err)
			}
			err = m.verifyUpgradeCompose(context.Background(), rec)
			if (err == nil) != spec.allowed {
				t.Fatalf("Compose verification = %v, allowed %v", err, spec.allowed)
			}
		})
	}
	rec.DNSProxyEnabled = false
	rec.DatabaseDirectory = "database"
	var err error
	runner.config, err = json.Marshal(map[string]any{"services": map[string]any{databaseService: map[string]any{
		"image": digest, "volumes": []map[string]string{{"type": "bind", "source": filepath.Join(m.root, rec.Slug, "database"), "target": "/var/lib/mysql"}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.verifyUpgradeCompose(context.Background(), rec); err == nil {
		t.Fatal("original database directory was accepted as an upgrade generation")
	}
}
