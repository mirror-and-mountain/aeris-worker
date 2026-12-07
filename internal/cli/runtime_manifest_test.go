package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/runtimerelease"
)

func TestRuntimeReleaseManifest(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is required to assemble the runtime release manifest")
	}
	script, err := filepath.Abs("../../deploy/wordpress/runtime-release-manifest.sh")
	if err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	targets := []string{"runtime", "development-tools", "setup", "ssh", "editor"}
	fixture := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		for _, target := range targets {
			data, err := json.Marshal(map[string]string{
				"target": target,
				"image":  "ghcr.io/mirror-and-mountain/aeris-worker-" + target + "@" + digest,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, target+".json"), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	run := func(dir, version, dbDigest string) ([]byte, error) {
		cmd := exec.Command("sh", script, dir)
		cmd.Env = append(os.Environ(),
			"VERSION="+version,
			"SOURCE_COMMIT="+strings.Repeat("b", 40),
			"REPOSITORY=Mirror-And-Mountain/aeris-worker",
			"MARIADB_DIGEST="+dbDigest,
			"MARIADB_SERIES=10.11",
		)
		return cmd.CombinedOutput()
	}
	t.Run("complete release", func(t *testing.T) {
		output, err := run(fixture(t), "v1.2.3-beta.1", digest)
		if err != nil {
			t.Fatalf("assemble manifest: %s (%v)", output, err)
		}
		var manifest struct {
			SchemaVersion int               `json:"schema_version"`
			Version       string            `json:"version"`
			SourceCommit  string            `json:"source_commit"`
			SiteUID       int               `json:"site_uid"`
			SiteGID       int               `json:"site_gid"`
			MariaDBSeries string            `json:"mariadb_series"`
			Images        map[string]string `json:"images"`
		}
		if err := json.Unmarshal(output, &manifest); err != nil {
			t.Fatalf("invalid JSON: %s (%v)", output, err)
		}
		if _, err := runtimerelease.Parse(bytes.NewReader(output), "v1.2.3-beta.1"); err != nil {
			t.Fatalf("published manifest failed worker validation: %v", err)
		}
		if manifest.SchemaVersion != 1 || manifest.Version != "v1.2.3-beta.1" ||
			manifest.SourceCommit != strings.Repeat("b", 40) || manifest.SiteUID != 33 || manifest.SiteGID != 33 || manifest.MariaDBSeries != "10.11" ||
			len(manifest.Images) != 6 || manifest.Images["mariadb"] != "docker.io/library/mariadb@"+digest {
			t.Fatalf("unexpected manifest: %+v", manifest)
		}
		for _, target := range targets {
			if want := "ghcr.io/mirror-and-mountain/aeris-worker-" + target + "@" + digest; manifest.Images[target] != want {
				t.Errorf("%s image = %q, want %q", target, manifest.Images[target], want)
			}
		}
	})
	for _, tc := range []struct {
		name    string
		version string
		db      string
		mutate  func(*testing.T, string)
	}{
		{"missing target", "v1.2.3", digest, func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "ssh.json")); err != nil {
				t.Fatal(err)
			}
		}},
		{"duplicate target", "v1.2.3", digest, func(t *testing.T, dir string) {
			data, err := os.ReadFile(filepath.Join(dir, "runtime.json"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "ssh.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"foreign image", "v1.2.3", digest, func(t *testing.T, dir string) {
			data := `{"target":"runtime","image":"ghcr.io/other/runtime@` + digest + `"}`
			if err := os.WriteFile(filepath.Join(dir, "runtime.json"), []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"invalid version", "v1.2.3-beta..1", digest, nil},
		{"invalid numeric prerelease", "v1.2.3-01", digest, nil},
		{"mutable database tag", "v1.2.3", "10.11", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := fixture(t)
			if tc.mutate != nil {
				tc.mutate(t, dir)
			}
			if output, err := run(dir, tc.version, tc.db); err == nil {
				t.Fatalf("invalid inputs produced a release manifest: %s", output)
			}
		})
	}
}
