package runtimerelease

import (
	"encoding/json"
	"strings"
	"testing"
)

func testManifest(t *testing.T) string {
	t.Helper()
	digest := "sha256:" + strings.Repeat("a", 64)
	manifest := Manifest{
		SchemaVersion: 1, Version: "v1.2.3-beta.1", SourceCommit: strings.Repeat("b", 40),
		SiteUID: 33, SiteGID: 33, MariaDBSeries: "10.11",
		Images: map[string]string{"mariadb": "docker.io/library/mariadb@" + digest},
	}
	for _, target := range []string{"runtime", "development-tools", "setup", "ssh", "editor"} {
		manifest.Images[target] = imagePrefix + target + "@" + digest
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
		{"unknown key", strings.Replace(valid, `"schema_version":1`, `"unexpected":true,"schema_version":1`, 1), "v1.2.3-beta.1"},
		{"duplicate key", strings.Replace(valid, `"schema_version":1`, `"schema_version":1,"schema_version":1`, 1), "v1.2.3-beta.1"},
		{"unversioned database", strings.Replace(valid, `"mariadb_series":"10.11"`, `"mariadb_series":"latest"`, 1), "v1.2.3-beta.1"},
		{"invalid database image", strings.Replace(valid, "docker.io/library/mariadb@", "docker.io/library/mysql@", 1), "v1.2.3-beta.1"},
		{"unexpected owner", strings.Replace(valid, `"site_uid":33`, `"site_uid":1000`, 1), "v1.2.3-beta.1"},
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
