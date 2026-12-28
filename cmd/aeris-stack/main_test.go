package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestListsRegisteredAppsAndAssemblesBuildContext(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"apps", "../../deploy"}, &out); err != nil || strings.TrimSpace(out.String()) != `["laravel","meros"]` {
		t.Fatalf("apps: %q %v", out.String(), err)
	}
	dir := filepath.Join(t.TempDir(), "context")
	if err := run([]string{"assemble", "../../deploy", "meros", dir}, &out); err != nil {
		t.Fatal(err)
	}
	dockerfile, err := os.ReadFile(filepath.Join(dir, "Dockerfile"))
	if err != nil || !bytes.Contains(dockerfile, []byte("AS development-tools")) || !bytes.Contains(dockerfile, []byte("AS runtime")) {
		t.Fatalf("assembled Dockerfile lacks shared and app stages: %v", err)
	}
	if err := run([]string{"assemble", "../../deploy", "unknown", filepath.Join(t.TempDir(), "x")}, &out); err == nil {
		t.Fatal("unknown app assembled")
	}
}
