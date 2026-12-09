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
			versions := map[string]string{"php": "8.4.12", "wp_cli": "2.12.0", "composer": "2.8.12", "node": "22.19.0", "npm": "10.9.3"}
			if target == "runtime" {
				versions["node"], versions["npm"] = "unavailable", "unavailable"
			}
			data, err := json.Marshal(map[string]any{
				"target":   target,
				"image":    "ghcr.io/mirror-and-mountain/aeris-worker-" + target + "@" + digest,
				"versions": map[string]any{"amd64": versions, "arm64": versions},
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
		var parsed runtimerelease.Manifest
		if err := json.Unmarshal(output, &parsed); err != nil || parsed.Versions["amd64"].Node != "22.19.0" {
			t.Fatalf("component versions missing: %+v %v", parsed.Versions, err)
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
		{"missing component versions", "v1.2.3", digest, func(t *testing.T, dir string) {
			path := filepath.Join(dir, "runtime.json")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var entry map[string]any
			if err := json.Unmarshal(data, &entry); err != nil {
				t.Fatal(err)
			}
			delete(entry, "versions")
			data, err = json.Marshal(entry)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"inconsistent component versions", "v1.2.3", digest, func(t *testing.T, dir string) {
			path := filepath.Join(dir, "ssh.json")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, bytes.ReplaceAll(data, []byte("8.4.12"), []byte("8.4.13")), 0600); err != nil {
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

func TestRuntimeImageVersionCollection(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is required to collect runtime component versions")
	}
	script, err := filepath.Abs("../../deploy/wordpress/runtime-image-versions.sh")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	log := filepath.Join(t.TempDir(), "docker.log")
	docker := `#!/bin/sh
echo "$*" >> "$TEST_DOCKER_LOG"
case "$1" in
    pull) exit 0 ;;
    run)
        if [ "${TEST_INCOMPLETE:-}" = 1 ]; then printf '8.4.12\n'; exit 0; fi
        printf '8.4.12\n2.12.0\n2.8.12\n22.19.0\n10.9.3\n'
        [ "${TEST_FAIL_RUN:-}" != 1 ] ;;
    *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(docker), 0700); err != nil {
		t.Fatal(err)
	}
	run := func(failure string) ([]byte, error) {
		cmd := exec.Command("sh", script, "example@sha256:"+strings.Repeat("a", 64), "development-tools")
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TEST_DOCKER_LOG="+log)
		if failure != "" {
			cmd.Env = append(cmd.Env, failure+"=1")
		}
		return cmd.Output()
	}
	output, err := run("")
	if err != nil {
		t.Fatal(err)
	}
	var versions map[string]runtimerelease.ComponentVersions
	if err := json.Unmarshal(output, &versions); err != nil || len(versions) != 2 || versions["arm64"].NPM != "10.9.3" {
		t.Fatalf("unexpected component versions: %s %v", output, err)
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"pull --platform linux/amd64", "pull --platform linux/arm64",
		"run --rm --platform linux/amd64 --network none --read-only", "run --rm --platform linux/arm64 --network none --read-only"} {
		if !strings.Contains(string(calls), expected) {
			t.Fatalf("missing isolated platform inspection %q: %s", expected, calls)
		}
	}
	if _, err := run("TEST_INCOMPLETE"); err == nil {
		t.Fatal("incomplete version observations were accepted")
	}
	if _, err := run("TEST_FAIL_RUN"); err == nil {
		t.Fatal("a failed image inspection was accepted")
	}
}
