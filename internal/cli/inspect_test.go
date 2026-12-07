package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInspectCommand(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "example")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "site.json"), []byte(`{"slug":"example","environment":"staging","project":"aeris-example-012345abcdef"}`), 0600); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 64)
	script := fmt.Sprintf(`#!/bin/sh
[ "$DOCKER_HOST" = "unix:///worker-test.sock" ] || exit 98
case "$1" in
info) echo daemon ;;
ps) [ "$4" = "label=com.docker.compose.project=aeris-example-012345abcdef" ] || exit 97; echo %s ;;
stats) echo '{"ID":"%s","CPUPerc":"50.00%%","MemUsage":"256 MiB / 1 GiB"}' ;;
*) exit 99 ;;
esac
`, id, id)
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AERIS_DATA_DIR", root)
	t.Setenv("AERIS_CONTAINER_ENGINE", "docker")
	t.Setenv("DOCKER_HOST", "unix:///worker-test.sock")
	var out, errOut bytes.Buffer
	if code := Run(context.Background(), []string{"inspect"}, &out, &errOut); code != 0 {
		t.Fatalf("inspect exit %d: %s", code, errOut.String())
	}
	for _, value := range []string{"Running site environments: 1", "SITE", "ENVIRONMENT", "CONTAINERS", "CPU", "MEMORY USED", "MEMORY LIMIT", "example", "staging", "50.00%", "256.00 MiB", "1024.00 MiB", "TOTAL"} {
		if !strings.Contains(out.String(), value) {
			t.Errorf("missing %q in %s", value, out.String())
		}
	}
}

func TestInspectCommandEmptyAndErrors(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(bin, "docker")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("AERIS_DATA_DIR", root)
	t.Setenv("AERIS_CONTAINER_ENGINE", "docker")
	var out, errOut bytes.Buffer
	if code := Run(context.Background(), []string{"inspect"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "No running site environments") {
		t.Fatalf("inspect exit %d: %s %s", code, out.String(), errOut.String())
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := Run(context.Background(), []string{"inspect"}, &out, &errOut); code != 1 || out.Len() != 0 || !strings.Contains(errOut.String(), "Docker is unavailable") {
		t.Fatalf("inspect exit %d: %s %s", code, out.String(), errOut.String())
	}
	t.Setenv("AERIS_CONTAINER_ENGINE", "podman")
	errOut.Reset()
	if code := Run(context.Background(), []string{"inspect"}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "Podman") {
		t.Fatalf("inspect exit %d: %s", code, errOut.String())
	}
}
