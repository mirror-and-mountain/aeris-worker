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
		{name: "templates/subdir/script.sh", data: "example"},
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
	templates := TemplatesPath(root, first)
	if path, err := Verify(root, first); err != nil || path != templates {
		t.Fatalf("retained release verification failed: %s %v", path, err)
	}
	if _, err := VerifyForUse(root, first); err == nil {
		t.Fatal("templates without immutable image selection were accepted")
	}
	info, err := os.Stat(filepath.Join(templates, "Dockerfile.aeris-runtime"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("generated Dockerfile is not private: %v %v", info, err)
	}
	if err := os.WriteFile(filepath.Join(templates, "compose.yaml"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Retain(root, reference, bundle); err == nil {
		t.Fatal("modified retained release accepted")
	}
	if _, err := Verify(root, first); err == nil {
		t.Fatal("modified retained release passed verification")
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
	bundle.Templates["Dockerfile.aeris-runtime"] = File{Data: []byte("bad"), Mode: 0600}
	if _, err := Retain(root, reference, bundle); err == nil {
		t.Fatal("generated Dockerfile collision accepted")
	}
	delete(bundle.Templates, "Dockerfile.aeris-runtime")
	if err := os.Symlink(t.TempDir(), filepath.Join(root, ".runtime-releases")); err != nil {
		t.Fatal(err)
	}
	if _, err := Retain(root, reference, bundle); err == nil {
		t.Fatal("symlinked cache accepted")
	}
}

func TestRetainKeepsEarlierBuildDefinitionsUsable(t *testing.T) {
	bundle, err := ReadArchive(bytes.NewReader(testReleaseArchive(t, nil)), "v1.2.3-beta.1")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	reference := releaseImagePrefix + "sha256:" + strings.Repeat("a", 64)
	current, err := Retain(root, reference, bundle)
	if err != nil {
		t.Fatal(err)
	}
	legacy := current
	legacy.BuildVersion = 0
	if err := os.Rename(snapshotDirectory(root, current), snapshotDirectory(root, legacy)); err != nil {
		t.Fatal(err)
	}
	oldDockerfile, err := derivedDockerfile(bundle, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(TemplatesPath(root, legacy), "Dockerfile.aeris-runtime"), []byte(oldDockerfile), 0600); err != nil {
		t.Fatal(err)
	}
	files := map[string]File{}
	err = filepath.WalkDir(snapshotDirectory(root, legacy), func(name string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		content, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(snapshotDirectory(root, legacy), name)
		if err != nil {
			return err
		}
		files[relative] = File{Data: content, Mode: int64(info.Mode().Perm())}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	legacy.Fingerprint = fingerprint(files)
	if _, err := Verify(root, legacy); err != nil {
		t.Fatalf("previous build definition rejected: %v", err)
	}
	current, err = Retain(root, reference, bundle)
	if err != nil {
		t.Fatalf("could not retain updated build definition: %v", err)
	}
	if _, err := Verify(root, legacy); err != nil {
		t.Fatalf("updated build replaced an existing snapshot: %v", err)
	}
	if _, err := Verify(root, current); err != nil {
		t.Fatalf("updated build is invalid: %v", err)
	}
}
