package runtimerelease

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/stack"
)

type tarEntry struct {
	name string
	data string
	kind byte
}

func TestReadDockerArchive(t *testing.T) {
	filename := os.Getenv("AERIS_RUNTIME_ARCHIVE_FIXTURE")
	if filename == "" {
		t.Skip("set AERIS_RUNTIME_ARCHIVE_FIXTURE to test a real Docker release archive")
	}
	file, err := os.Open(filename)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := ReadArchive(file, "v1.2.3-beta.1"); err != nil {
		t.Fatalf("real Docker release archive rejected: %v", err)
	}
}

func TestDockerBuiltReleaseArchive(t *testing.T) {
	if os.Getenv("AERIS_DOCKER_RELEASE_SMOKE") != "1" {
		t.Skip("set AERIS_DOCKER_RELEASE_SMOKE=1 to build a disposable local release image")
	}
	dir := t.TempDir()
	templates, err := stack.Load(filepath.Join("..", "..", "deploy"))
	if err != nil {
		t.Fatal(err)
	}
	if err := stack.Write(filepath.Join(dir, "templates"), templates); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "runtime-release.json"), []byte(testManifest(t)), 0644); err != nil {
		t.Fatal(err)
	}
	dockerfile := "FROM scratch\nCOPY runtime-release.json /runtime-release.json\nCOPY templates /templates\n"
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0644); err != nil {
		t.Fatal(err)
	}
	var suffix [16]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	image := "aeris-release-smoke:" + hex.EncodeToString(suffix[:])
	command := exec.Command("docker", "build", "--network=none", "--tag", image, dir)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build local release image: %v\n%s", err, output)
	}
	t.Cleanup(func() {
		if output, err := exec.Command("docker", "image", "rm", image).CombinedOutput(); err != nil {
			t.Errorf("remove disposable release image: %v\n%s", err, output)
		}
	})
	archive := filepath.Join(dir, "release.tar")
	if output, err := exec.Command("docker", "image", "save", "--output", archive, image).CombinedOutput(); err != nil {
		t.Fatalf("export local release image: %v\n%s", err, output)
	}
	file, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	bundle, err := ReadArchive(file, "v1.2.3-beta.1")
	if err != nil {
		t.Fatalf("worker rejected a locally built release archive: %v", err)
	}
	if !bytes.Equal(bundle.Templates["shared/compose.yaml"].Data, templates["shared/compose.yaml"].Data) {
		t.Fatalf("release archive did not preserve the compose template: %v", err)
	}
}

func testTar(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var output bytes.Buffer
	writer := tar.NewWriter(&output)
	for _, entry := range entries {
		kind := entry.kind
		if kind == 0 {
			kind = tar.TypeReg
		}
		header := &tar.Header{Name: entry.name, Mode: 0644, Typeflag: kind}
		if kind == tar.TypeReg {
			header.Size = int64(len(entry.data))
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if kind == tar.TypeReg {
			if _, err := writer.Write([]byte(entry.data)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

func testReleaseArchive(t *testing.T, extra []tarEntry) []byte {
	t.Helper()
	templates, err := stack.Load(filepath.Join("..", "..", "deploy"))
	if err != nil {
		t.Fatal(err)
	}
	files := []tarEntry{{name: "templates/", kind: tar.TypeDir}}
	for name, file := range templates {
		files = append(files, tarEntry{name: "templates/" + name, data: string(file.Data)})
	}
	files = append(files, extra...)
	layer1 := testTar(t, []tarEntry{{name: "runtime-release.json", data: testManifest(t)}})
	layer2 := testTar(t, files)
	return testTar(t, []tarEntry{
		{name: "manifest.json", data: `[{"Config":"config.json","Layers":["a/layer.tar","b/layer.tar"]}]`},
		{name: "a/layer.tar", data: string(layer1)},
		{name: "b/layer.tar", data: string(layer2)},
	})
}

func TestReadArchiveValidatesTemplatesAndManifest(t *testing.T) {
	bundle, err := ReadArchive(bytes.NewReader(testReleaseArchive(t, []tarEntry{
		{name: "templates/shared/extra/", kind: tar.TypeDir},
		{name: "templates/shared/extra/install.js", data: "example"},
	})), "v1.2.3-beta.1")
	if err != nil {
		t.Fatal(err)
	}
	if bundle.Manifest.MariaDBSeries != "10.11" || string(bundle.Templates["shared/extra/install.js"].Data) != "example" {
		t.Fatalf("unexpected bundle: %+v", bundle)
	}
}

func TestReadArchiveRejectsUnsafeOrIncompleteBundles(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra []tarEntry
	}{
		{"path traversal", []tarEntry{{name: "templates/../outside", data: "bad"}}},
		{"absolute path", []tarEntry{{name: "/outside", data: "bad"}}},
		{"symlink", []tarEntry{{name: "templates/link", kind: tar.TypeSymlink}}},
		{"whiteout", []tarEntry{{name: "templates/shared/.wh.compose.yaml", data: ""}}},
		{"nested whiteout", []tarEntry{{name: "templates/.wh.hidden/file", data: ""}}},
		{"duplicate", []tarEntry{{name: "templates/shared/compose.yaml", data: "replacement"}}},
		{"stray template", []tarEntry{{name: "templates/compose.yaml", data: "flat"}}},
		{"unregistered app", []tarEntry{{name: "templates/apps/other/Dockerfile", data: "FROM scratch AS runtime"}}},
		{"file directory collision", []tarEntry{{name: "templates/shared/conflict", data: "file"}, {name: "templates/shared/conflict/file", data: "file"}}},
		{"unexpected file", []tarEntry{{name: "unexpected", data: "bad"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ReadArchive(bytes.NewReader(testReleaseArchive(t, tc.extra)), "v1.2.3-beta.1"); err == nil {
				t.Fatal("unsafe archive accepted")
			}

		})
	}

	for _, input := range [][]byte{
		testTar(t, []tarEntry{{name: "manifest.json", data: `[{"Layers":["missing"]}]`}}),
		testTar(t, []tarEntry{{name: "manifest.json", data: `[{},{}]`}}),
		[]byte(strings.Repeat("x", maxArchiveSize+1)),
	} {
		if _, err := ReadArchive(bytes.NewReader(input), "v1.2.3-beta.1"); err == nil {
			t.Fatal("invalid archive accepted")
		}
	}
	archive := testReleaseArchive(t, nil)
	if _, err := ReadArchive(bytes.NewReader(archive), "v2.0.0"); err == nil {
		t.Fatal("archive accepted for different version")
	}
}

func TestReadArchiveValidatesCompressedLayerDigestAndSize(t *testing.T) {
	layer := testTar(t, []tarEntry{{name: "runtime-release.json", data: testManifest(t)}})
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write(layer); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(compressed.Bytes())
	layerName := "blobs/sha256/" + hex.EncodeToString(sum[:])
	manifest, err := json.Marshal([]map[string]any{{"Layers": []string{layerName}}})
	if err != nil {
		t.Fatal(err)
	}
	archive := testTar(t, []tarEntry{
		{name: "manifest.json", data: string(manifest)},
		{name: layerName, data: compressed.String() + "tampering"},
	})
	if _, err := ReadArchive(bytes.NewReader(archive), "v1.2.3-beta.1"); err == nil ||
		!strings.Contains(err.Error(), "digest") {
		t.Fatalf("tampered layer did not fail its digest check: %v", err)
	}
	compressed.Reset()
	writer = gzip.NewWriter(&compressed)
	if _, err := writer.Write(bytes.Repeat([]byte{0}, maxArchiveSize+1)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	archive = testTar(t, []tarEntry{
		{name: "manifest.json", data: `[{"Layers":["layer.tar"]}]`},
		{name: "layer.tar", data: compressed.String()},
	})
	if _, err := ReadArchive(bytes.NewReader(archive), "v1.2.3-beta.1"); err == nil ||
		!strings.Contains(err.Error(), "size limit") {
		t.Fatalf("oversized compressed layer was not rejected: %v", err)
	}
}
