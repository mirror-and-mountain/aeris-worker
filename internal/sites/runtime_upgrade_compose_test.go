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
	rec := record{Site: Site{Slug: "example"}, DatabaseDirectory: "database-runtime-" + strings.Repeat("a", 32),
		Runtime: &runtimeBinding{Release: runtimerelease.Snapshot{Manifest: runtimerelease.Manifest{Images: map[string]string{"mariadb": digest}}}}}
	directory := filepath.Join(m.root, rec.Slug, rec.DatabaseDirectory)
	for _, spec := range []struct {
		name    string
		image   string
		mounts  []map[string]string
		allowed bool
	}{
		{"fresh database", digest, []map[string]string{{"type": "bind", "source": directory, "target": "/var/lib/mysql"}}, true},
		{"wrong image", "mariadb:latest", []map[string]string{{"type": "bind", "source": directory, "target": "/var/lib/mysql"}}, false},
		{"old directory", digest, []map[string]string{{"type": "bind", "source": filepath.Join(m.root, rec.Slug, "database"), "target": "/var/lib/mysql"}}, false},
		{"named volume", digest, []map[string]string{{"type": "volume", "source": directory, "target": "/var/lib/mysql"}}, false},
		{"additional mount", digest, []map[string]string{{"type": "bind", "source": directory, "target": "/var/lib/mysql"}, {"type": "bind", "source": "/tmp", "target": "/other"}}, false},
	} {
		t.Run(spec.name, func(t *testing.T) {
			config := map[string]any{"services": map[string]any{"mariadb": map[string]any{"image": spec.image, "volumes": spec.mounts}}}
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
	rec.DatabaseDirectory = "database"
	var err error
	runner.config, err = json.Marshal(map[string]any{"services": map[string]any{"mariadb": map[string]any{
		"image": digest, "volumes": []map[string]string{{"type": "bind", "source": filepath.Join(m.root, rec.Slug, "database"), "target": "/var/lib/mysql"}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.verifyUpgradeCompose(context.Background(), rec); err == nil {
		t.Fatal("original database directory was accepted as an upgrade generation")
	}
}
