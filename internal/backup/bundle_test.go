package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBundleRoundTrip(t *testing.T) {
	dir := t.TempDir()
	files := filepath.Join(dir, "source")
	if err := os.MkdirAll(filepath.Join(files, "public", "wp-content"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(files, "public", "wp-config.php"), []byte("private config"), 0640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../wp-config.php", filepath.Join(files, "public", "wp-content", "config-link")); err != nil {
		t.Fatal(err)
	}
	database := filepath.Join(dir, "dump.sql")
	if err := os.WriteFile(database, []byte("SQL"), 0600); err != nil {
		t.Fatal(err)
	}
	want := testManifest()
	var bundle bytes.Buffer
	if err := Write(&bundle, files, database, want); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(dir, "stage")
	got, err := Extract(&bundle, stage)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("manifest = %#v; want %#v", got, want)
	}
	for file, expected := range map[string]string{
		"database.sql":                        "SQL",
		"files/public/wp-config.php":          "private config",
		"files/public/wp-content/config-link": "private config",
	} {
		actual, err := os.ReadFile(filepath.Join(stage, file))
		if err != nil || string(actual) != expected {
			t.Fatalf("%s: %q, %v", file, actual, err)
		}
	}
	info, err := os.Stat(filepath.Join(stage, "files/public/wp-config.php"))
	if err != nil || info.Mode().Perm() != 0640 {
		t.Fatalf("file permissions: %v, %v", info, err)
	}
}

func TestExtractLimitedRejectsOversizedBundles(t *testing.T) {
	dir := t.TempDir()
	files := filepath.Join(dir, "files")
	if err := os.Mkdir(files, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(files, "theme"), bytes.Repeat([]byte("x"), 256), 0600); err != nil {
		t.Fatal(err)
	}
	database := filepath.Join(dir, "database")
	if err := os.WriteFile(database, []byte("sql"), 0600); err != nil {
		t.Fatal(err)
	}
	var bundle bytes.Buffer
	if err := Write(&bundle, files, database, testManifest()); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name       string
		maxBytes   int64
		maxEntries int
	}{
		{"bytes", 200, 100},
		{"entries", 1024, 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := ExtractLimited(bytes.NewReader(bundle.Bytes()), filepath.Join(t.TempDir(), "stage"), test.maxBytes, test.maxEntries)
			if err == nil || !strings.Contains(err.Error(), "extraction limits") {
				t.Fatalf("expected limit error, got %v", err)
			}
		})
	}
}

func TestWriteRejectsEscapingSymlinkAndEmptyDatabase(t *testing.T) {
	dir := t.TempDir()
	files := filepath.Join(dir, "files")
	if err := os.Mkdir(files, 0700); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(dir, "database")
	if err := os.WriteFile(db, []byte("sql"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../database", filepath.Join(files, "link")); err != nil {
		t.Fatal(err)
	}
	manifest := testManifest()
	if err := Write(&bytes.Buffer{}, files, db, manifest); err == nil {
		t.Fatal("expected escaping symlink to be rejected")
	}
	if err := os.WriteFile(db, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := Write(&bytes.Buffer{}, files, db, manifest); err == nil {
		t.Fatal("expected empty database to be rejected")
	}
}

func TestExtractRejectsUnsafeBundles(t *testing.T) {
	manifest, err := json.Marshal(testManifest())
	if err != nil {
		t.Fatal(err)
	}
	tests := map[string][]tar.Header{
		"traversal": {
			{Name: "files", Typeflag: tar.TypeDir, Mode: 0700},
			{Name: "files/../../escape", Typeflag: tar.TypeReg, Mode: 0600},
		},
		"duplicate": {
			{Name: "files", Typeflag: tar.TypeDir, Mode: 0700},
			{Name: "files", Typeflag: tar.TypeDir, Mode: 0700},
		},
		"escaping symlink": {
			{Name: "files", Typeflag: tar.TypeDir, Mode: 0700},
			{Name: "files/link", Typeflag: tar.TypeSymlink, Linkname: "../../outside"},
		},
		"symlink parent": {
			{Name: "files", Typeflag: tar.TypeDir, Mode: 0700},
			{Name: "files/link", Typeflag: tar.TypeSymlink, Linkname: "."},
			{Name: "files/link/child", Typeflag: tar.TypeReg, Mode: 0600},
		},
		"hard link": {
			{Name: "files", Typeflag: tar.TypeDir, Mode: 0700},
			{Name: "files/link", Typeflag: tar.TypeLink, Linkname: "database.sql"},
		},
	}
	for name, entries := range tests {
		t.Run(name, func(t *testing.T) {
			var data bytes.Buffer
			gz := gzip.NewWriter(&data)
			tw := tar.NewWriter(gz)
			for _, entry := range []struct {
				header tar.Header
				body   string
			}{
				{tar.Header{Name: "manifest.json", Typeflag: tar.TypeReg, Mode: 0600, Size: int64(len(manifest))}, string(manifest)},
				{tar.Header{Name: "database.sql", Typeflag: tar.TypeReg, Mode: 0600, Size: 3}, "sql"},
			} {
				if err := tw.WriteHeader(&entry.header); err != nil {
					t.Fatal(err)
				}
				if _, err := tw.Write([]byte(entry.body)); err != nil {
					t.Fatal(err)
				}
			}
			for _, entry := range entries {
				if err := tw.WriteHeader(&entry); err != nil {
					t.Fatal(err)
				}
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			if _, err := Extract(&data, filepath.Join(dir, "stage")); err == nil {
				t.Fatal("unsafe archive accepted")
			}
			if _, err := os.Stat(filepath.Join(dir, "escape")); !os.IsNotExist(err) {
				t.Fatalf("archive wrote outside staging: %v", err)
			}
		})
	}
}

func TestExtractRejectsCorruptCompression(t *testing.T) {
	dir := t.TempDir()
	files := filepath.Join(dir, "files")
	if err := os.Mkdir(files, 0700); err != nil {
		t.Fatal(err)
	}

	db := filepath.Join(dir, "database")
	if err := os.WriteFile(db, []byte("sql"), 0600); err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	if err := Write(&data, files, db, testManifest()); err != nil {
		t.Fatal(err)
	}
	corrupt := data.Bytes()
	corrupt[len(corrupt)-5] ^= 0xff
	if _, err := Extract(bytes.NewReader(corrupt), filepath.Join(dir, "stage")); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("expected checksum error, got %v", err)
	}
}

func TestExtractRefusesExistingStagingDirectory(t *testing.T) {
	dir := t.TempDir()
	sentinel := filepath.Join(dir, "keep")
	if err := os.WriteFile(sentinel, []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}

	if _, err := Extract(bytes.NewReader(nil), dir); err == nil {
		t.Fatal("expected existing staging directory to be rejected")
	}
	content, err := os.ReadFile(sentinel)
	if err != nil || string(content) != "unchanged" {
		t.Fatalf("existing staging directory was modified: %q, %v", content, err)
	}
}

func testManifest() Manifest {
	return Manifest{Application: "meros", Version: FormatVersion, SiteSlug: "site", ThemeSlug: "theme", Environment: "production",
		URL: "https://example.test", TablePrefix: "custom_", CreatedAt: time.Now().UTC()}
}

func TestManifestRequiresPortableSiteMetadata(t *testing.T) {
	tests := map[string]func(*Manifest){
		"unknown version": func(m *Manifest) { m.Version++ },
		"missing theme":   func(m *Manifest) { m.ThemeSlug = "" },
		"unknown environment": func(m *Manifest) {
			m.Environment = "unknown"
		},
		"invalid prefix": func(m *Manifest) { m.TablePrefix = "wp-!" },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			manifest := testManifest()
			change(&manifest)
			if manifest.valid() {
				t.Fatal("invalid portable metadata accepted")
			}
		})
	}
}
