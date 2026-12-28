package runtimerelease

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/apps"
)

func testManifest(t *testing.T) string {
	t.Helper()
	digest := "sha256:" + strings.Repeat("a", 64)
	manifest := Manifest{
		SchemaVersion: SchemaVersion, Version: "v1.2.3-beta.1", SourceCommit: strings.Repeat("b", 40),
		SiteUID: 33, SiteGID: 33, MariaDBSeries: "10.11",
		Images:       map[string]string{"mariadb": "docker.io/library/mariadb@" + digest},
		Applications: make(map[string]ApplicationImages),
	}
	for _, role := range SharedImages {
		manifest.Images[role] = ImageName("", role) + "@" + digest
	}
	for _, app := range apps.IDs() {
		manifest.Applications[app] = ApplicationImages{
			Runtime: ImageName(app, "runtime") + "@" + digest,
			Setup:   ImageName(app, "setup") + "@" + digest,
		}
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestParseManifestRequiresImmutableMatchingRelease(t *testing.T) {
	valid := testManifest(t)
	if _, err := Parse(strings.NewReader(valid), "v1.2.3-beta.1"); err != nil {
		t.Fatalf("valid release rejected: %v", err)
	}

	for _, tc := range []struct {
		name, input, expected string
	}{
		{"wrong version", valid, "v1.2.4"},
		{"invalid prerelease", strings.Replace(valid, "v1.2.3-beta.1", "v1.2.3-01", 1), "v1.2.3-01"},
		{"mutable runtime", strings.Replace(valid, "@sha256:"+strings.Repeat("a", 64), ":latest", 1), "v1.2.3-beta.1"},
		{"foreign repository", strings.Replace(valid, imagePrefix, "ghcr.io/foreign/aeris-worker-", 1), "v1.2.3-beta.1"},
		{"unknown key", strings.Replace(valid, `"schema_version":2`, `"unexpected":true,"schema_version":2`, 1), "v1.2.3-beta.1"},
		{"duplicate key", strings.Replace(valid, `"schema_version":2`, `"schema_version":2,"schema_version":2`, 1), "v1.2.3-beta.1"},
		{"unversioned database", strings.Replace(valid, `"mariadb_series":"10.11"`, `"mariadb_series":"latest"`, 1), "v1.2.3-beta.1"},
		{"invalid database image", strings.Replace(valid, "docker.io/library/mariadb@", "docker.io/library/mysql@", 1), "v1.2.3-beta.1"},
		{"unexpected owner", strings.Replace(valid, `"site_uid":33`, `"site_uid":1000`, 1), "v1.2.3-beta.1"},
		{"old schema", strings.Replace(valid, `"schema_version":2`, `"schema_version":1`, 1), "v1.2.3-beta.1"},
		{"missing app", strings.Replace(valid, `"applications":{"laravel":`, `"applications":{"other":`, 1), "v1.2.3-beta.1"},
		{"app image under wrong app", strings.Replace(valid, "aeris-worker-meros-runtime@", "aeris-worker-runtime@", 1), "v1.2.3-beta.1"},
		{"trailing data", valid + `{}`, "v1.2.3-beta.1"},
		{"too large", valid + strings.Repeat(" ", 65537), "v1.2.3-beta.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse(strings.NewReader(tc.input), tc.expected); err == nil {
				t.Fatal("invalid release was accepted")
			}
		})
	}
}

func TestParseManifestValidatesOptionalComponentVersions(t *testing.T) {
	var manifest Manifest
	if err := json.Unmarshal([]byte(testManifest(t)), &manifest); err != nil {
		t.Fatal(err)
	}
	versions := ComponentVersions{PHP: "8.4.12", WPCLI: "2.12.0", Composer: "2.8.12", Node: "22.19.0", NPM: "10.9.3"}
	manifest.Versions = map[string]ComponentVersions{"amd64": versions, "arm64": versions}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := Parse(strings.NewReader(string(data)), manifest.Version)
	if err != nil || parsed.Versions["arm64"] != versions {
		t.Fatalf("valid component versions rejected: %+v %v", parsed.Versions, err)
	}
	for _, invalid := range []string{
		strings.Replace(string(data), `"8.4.12"`, `"latest"`, 1),
		strings.Replace(string(data), `"wp_cli":"2.12.0"`, `"wp_cli":"2.12.0","extra":"1.0.0"`, 1),
		strings.Replace(string(data), `"arm64"`, `"other"`, 1),
	} {
		if _, err := Parse(strings.NewReader(invalid), manifest.Version); err == nil {
			t.Fatal("invalid component metadata accepted")
		}
	}
}
