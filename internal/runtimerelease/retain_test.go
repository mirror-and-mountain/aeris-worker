package runtimerelease

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRetainIsPrivateIdempotentAndRejectsChangedFiles(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	bundle, err := ReadArchive(bytes.NewReader(testReleaseArchive(t, []tarEntry{
		{name: "templates/shared/subdir/script.sh", data: "example"},
	})), "v1.2.3-beta.1")
	if err != nil {
		t.Fatal(err)
	}
	reference := releaseImagePrefix + "sha256:" + strings.Repeat("a", 64)
	first, err := Retain(root, reference, bundle)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Retain(root, reference, bundle)
	if err != nil || second.Fingerprint != first.Fingerprint || first.Fingerprint == "" {
		t.Fatalf("retention was not idempotent: %+v %v", second, err)
	}
	templates := TemplatesPath(root, first, "meros")
	if path, err := VerifyForUse(root, first); err != nil || filepath.Join(path, "meros") != templates {
		t.Fatalf("retained release verification failed: %s %v", path, err)
	}
	if _, err := os.Stat(filepath.Join(templates, "subdir", "script.sh")); err != nil {
		t.Fatalf("shared template was not assembled into the app: %v", err)
	}
	info, err := os.Stat(filepath.Join(templates, "Dockerfile.aeris-runtime"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("generated Dockerfile is not private: %v %v", info, err)
	}
	compose := filepath.Join(templates, "compose.yaml")
	original, err := os.ReadFile(compose)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(compose, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Retain(root, reference, bundle); err == nil {
		t.Fatal("modified retained release accepted")
	}
	if _, err := Verify(root, first); err == nil {
		t.Fatal("modified retained release passed verification")
	}
	if err := os.WriteFile(compose, original, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(root, first); err != nil {
		t.Fatalf("restored release failed verification: %v", err)
	}
	// Source edits with a matching fingerprint must still assemble to the retained templates.
	files, err := snapshotFiles(bundle)
	if err != nil {
		t.Fatal(err)
	}
	files[filepath.Join("source", "shared", "subdir", "script.sh")] = File{Data: []byte("forged"), Mode: 0600}
	source := filepath.Join(filepath.Dir(templates), "..", "source", "shared", "subdir", "script.sh")
	if err := os.WriteFile(source, []byte("forged"), 0600); err != nil {
		t.Fatal(err)
	}
	first.Fingerprint = fingerprint(files)
	if _, err := Verify(root, first); err == nil || !strings.Contains(err.Error(), "build definition") {
		t.Fatalf("assembled templates that differ from their source passed verification: %v", err)
	}
}

func TestRetainRejectsUnsafeBundlesAndDirectories(t *testing.T) {
	bundle, err := ReadArchive(bytes.NewReader(testReleaseArchive(t, nil)), "v1.2.3-beta.1")
	if err != nil {
		t.Fatal(err)
	}

	reference := releaseImagePrefix + "sha256:" + strings.Repeat("a", 64)
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	bundle.Templates["../escape"] = File{Data: []byte("bad"), Mode: 0600}
	if _, err := Retain(root, reference, bundle); err == nil {
		t.Fatal("traversal accepted")
	}
	delete(bundle.Templates, "../escape")
	bundle.Templates["shared/Dockerfile.aeris-runtime"] = File{Data: []byte("bad"), Mode: 0600}
	if _, err := Retain(root, reference, bundle); err == nil {
		t.Fatal("generated Dockerfile collision accepted")
	}
	delete(bundle.Templates, "shared/Dockerfile.aeris-runtime")
	if err := os.Symlink(t.TempDir(), filepath.Join(root, ".runtime-releases")); err != nil {
		t.Fatal(err)
	}
	if _, err := Retain(root, reference, bundle); err == nil {
		t.Fatal("symlinked cache accepted")
	}
}
