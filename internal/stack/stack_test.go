package stack

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func sourceFixture() map[string]File {
	files := map[string]File{
		"shared/Dockerfile":           {Data: []byte("FROM php AS base\n"), Mode: 0644},
		"apps/meros/Dockerfile.meros": {Data: []byte("FROM base AS runtime\n"), Mode: 0644},
		"apps/meros/meros-setup.sh":   {Data: []byte("#!/bin/sh"), Mode: 0755},
		"apps/meros/README.md":        {Data: []byte("docs"), Mode: 0644},
	}
	for _, name := range RequiredTemplates {
		if name != "Dockerfile" {
			files["shared/"+name] = File{Data: []byte(name), Mode: 0644}
		}
	}
	return files
}

func TestAssembleMergesSharedAndAppTemplates(t *testing.T) {
	files := sourceFixture()
	files["apps/meros/compose.ssh.meros.yaml"] = File{Data: []byte("overlay"), Mode: 0644}
	files["apps/meros/meros-services/queue/run"] = File{Data: []byte("#!/bin/sh"), Mode: 0755}
	assembled, err := Assemble(files, "meros")
	if err != nil {
		t.Fatal(err)
	}
	if got := string(assembled["Dockerfile"].Data); got != "FROM php AS base\n\nFROM base AS runtime\n" {
		t.Fatalf("Dockerfile = %q", got)
	}
	if string(assembled["compose.ssh.meros.yaml"].Data) != "overlay" || assembled["meros-setup.sh"].Mode != 0755 ||
		assembled["meros-services/queue/run"].Mode != 0755 {
		t.Fatalf("app files were not merged: %v", assembled)
	}
	if _, ok := assembled["README.md"]; ok {
		t.Fatal("app documentation was assembled")
	}
}

func TestAssembleRejectsInvalidAppTemplates(t *testing.T) {
	for name, mutate := range map[string]func(map[string]File){
		"collision":       func(f map[string]File) { f["apps/meros/compose.yaml"] = File{Data: []byte("x")} },
		"orphan overlay":  func(f map[string]File) { f["apps/meros/compose.missing.meros.yaml"] = File{Data: []byte("x")} },
		"no app stages":   func(f map[string]File) { delete(f, "apps/meros/Dockerfile.meros") },
		"no setup script": func(f map[string]File) { delete(f, "apps/meros/meros-setup.sh") },
		"unnamed file":    func(f map[string]File) { f["apps/meros/setup.sh"] = File{Data: []byte("x")} },
		"other app file":  func(f map[string]File) { f["apps/meros/compose.ssh.laravel.yaml"] = File{Data: []byte("x")} },
		"plain overlay":   func(f map[string]File) { f["apps/meros/compose.ssh.app.yaml"] = File{Data: []byte("x")} },
		"missing layer":   func(f map[string]File) { delete(f, "shared/compose.setup.yaml") },
	} {
		t.Run(name, func(t *testing.T) {
			files := sourceFixture()
			mutate(files)
			if _, err := Assemble(files, "meros"); err == nil {
				t.Fatal("Assemble succeeded")
			}
		})
	}
	if _, err := Assemble(sourceFixture(), "ssh"); err == nil {
		t.Fatal("Assemble accepted a reserved app ID")
	}
}

func TestValidateRejectsStrayTemplates(t *testing.T) {
	files := sourceFixture()
	files["apps/README.md"] = File{Data: []byte("x")}
	if err := Validate(files); err == nil {
		t.Fatal("Validate accepted a file outside an app directory")
	}
}

func TestLoadIgnoresFinderMetadata(t *testing.T) {
	dir := t.TempDir()
	files := sourceFixture()
	for _, name := range []string{"apps/.DS_Store", "apps/meros/.DS_Store", "shared/.DS_Store"} {
		files[name] = File{Data: []byte("Finder metadata"), Mode: 0644}
	}
	for name, file := range files {
		target := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, file.Data, os.FileMode(file.Mode)); err != nil {
			t.Fatal(err)
		}
	}
	loaded, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(loaded); err != nil {
		t.Fatal(err)
	}
	if got, want := len(loaded), len(sourceFixture()); got != want {
		t.Fatalf("loaded %d files, want %d", got, want)
	}
}

func TestComposeFilesAddsOverlaysWhenPresent(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"compose.yaml", "compose.meros.yaml", "compose.laravel.yaml", "compose.dev.yaml"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	got := ComposeFiles(dir, "meros", "compose.yaml", "compose.dev.yaml")
	want := []string{"-f", filepath.Join(dir, "compose.yaml"), "-f", filepath.Join(dir, "compose.meros.yaml"),
		"-f", filepath.Join(dir, "compose.dev.yaml")}
	if !slices.Equal(got, want) {
		t.Fatalf("ComposeFiles = %v", got)
	}
}

func TestPrepareAssemblesRepositoryTemplates(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, AssembledDir, "retired"), 0700); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := Prepare("../../deploy", root); err != nil {
			t.Fatal(err)
		}
	}
	dockerfile, err := os.ReadFile(filepath.Join(Dir(root, "meros"), "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{" AS base", " AS development-tools", " AS ssh", " AS editor", " AS runtime", " AS setup"} {
		if !strings.Contains(string(dockerfile), stage) {
			t.Errorf("assembled Dockerfile is missing stage%s", stage)
		}
	}
	entries, err := os.ReadDir(filepath.Join(root, AssembledDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Name() != "laravel" || entries[1].Name() != "meros" {
		t.Fatalf("assembled entries = %v", entries)
	}
	info, err := os.Stat(filepath.Join(Dir(root, "meros"), "meros-setup.sh"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("meros-setup.sh mode = %v, %v", info, err)
	}
}
