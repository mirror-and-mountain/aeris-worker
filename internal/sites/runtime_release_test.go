package sites

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/runtimerelease"
)

type runtimeReleaseRunner struct {
	fakeRunner
	archive []byte
}

func (r *runtimeReleaseRunner) RunSplit(_ context.Context, _ string, args, _ []string, out, _ io.Writer) error {
	if len(args) > 1 && args[0] == "image" && args[1] == "save" {
		_, err := out.Write(r.archive)
		return err
	}
	return nil
}

func runtimeTestTar(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var output bytes.Buffer
	writer := tar.NewWriter(&output)
	for name, content := range files {
		if err := writer.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

func TestInspectRuntimeReleaseRetainsVerifiedTemplatesWithoutCreatingASite(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	manifest := runtimerelease.Manifest{
		SchemaVersion: 1, Version: "v1.0.0", SourceCommit: strings.Repeat("b", 40),
		SiteUID: 33, SiteGID: 33, MariaDBSeries: "10.11",
		Images: map[string]string{"mariadb": "docker.io/library/mariadb@" + digest},
	}

	for _, name := range []string{"runtime", "development-tools", "setup", "ssh", "editor"} {
		manifest.Images[name] = "ghcr.io/mirror-and-mountain/aeris-worker-" + name + "@" + digest
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	templates := map[string][]byte{"runtime-release.json": manifestBytes}
	for _, name := range []string{"Dockerfile", "compose.yaml", "compose.dev.yaml", "compose.setup.yaml",
		"compose.ssh.yaml", "compose.editor.yaml", "compose.sync.yaml", "compose.seed.yaml", "compose.ssh.sync.yaml",
		"compose.dns.yaml", "compose.dns.base.yaml", "compose.dns.dev.yaml", "compose.dns.setup.yaml",
		"compose.dns.ssh.yaml", "compose.dns.editor.yaml"} {
		content := []byte(name)
		if strings.HasPrefix(name, "compose.dns.") {
			content, err = os.ReadFile(filepath.Join("..", "..", "deploy", "wordpress", name))
			if err != nil {
				t.Fatal(err)
			}
		}
		templates["templates/"+name] = content
	}
	templates["templates/compose.yaml"] = []byte("${AERIS_WORDPRESS_IMAGE ${AERIS_MARIADB_IMAGE ${AERIS_RUNTIME_DOCKERFILE")
	templates["templates/compose.dev.yaml"] = []byte("${AERIS_DEV_TOOLS_IMAGE ${AERIS_MARIADB_IMAGE ${AERIS_RUNTIME_DOCKERFILE")
	templates["templates/compose.setup.yaml"] = []byte("${AERIS_SETUP_IMAGE ${AERIS_RUNTIME_DOCKERFILE")
	templates["templates/compose.ssh.yaml"] = []byte("${AERIS_SSH_IMAGE ${AERIS_RUNTIME_DOCKERFILE")
	templates["templates/compose.editor.yaml"] = []byte("${AERIS_EDITOR_IMAGE ${AERIS_RUNTIME_DOCKERFILE")
	validCompose := templates["templates/compose.yaml"]
	templates["templates/compose.yaml"] = []byte("services: {}")
	invalidLayer := runtimeTestTar(t, templates)
	invalidRunner := &runtimeReleaseRunner{archive: runtimeTestTar(t, map[string][]byte{
		"manifest.json": []byte(`[{"Layers":["layer.tar"]}]`),
		"layer.tar":     invalidLayer,
	})}
	invalidManager := newTestManager(t, invalidRunner)
	reference := "ghcr.io/mirror-and-mountain/aeris-worker-release@" + digest
	if _, err := invalidManager.InspectRuntimeRelease(context.Background(), reference, "v1.0.0"); err == nil {
		t.Fatal("inspection accepted templates that cannot select immutable images")
	}
	templates["templates/compose.yaml"] = validCompose
	layer := runtimeTestTar(t, templates)
	runner := &runtimeReleaseRunner{archive: runtimeTestTar(t, map[string][]byte{
		"manifest.json": []byte(`[{"Layers":["layer.tar"]}]`),
		"layer.tar":     layer,
	})}
	m := newTestManager(t, runner)
	got, err := m.InspectRuntimeRelease(context.Background(), reference, "v1.0.0")
	if err != nil || got.Version != "v1.0.0" {
		t.Fatalf("inspect: %+v %v", got, err)
	}
	sites, err := m.List()
	if err != nil || len(sites) != 0 {
		t.Fatalf("runtime cache appeared as a site: %+v %v", sites, err)
	}
	maintenanceRoot := t.TempDir()
	if err := os.Chmod(maintenanceRoot, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(maintenanceRoot, ".worker.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(maintenanceRoot, ".runtime-releases"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := ValidateWorkerDataDirectory(maintenanceRoot); err != nil {
		t.Fatalf("runtime cache invalidated worker data: %v", err)
	}
	m.runtimeDefaultErr = io.ErrUnexpectedEOF
	if err := m.applyRuntimeDefault(&record{}); err == nil {
		t.Fatal("broken default silently fell back to mutable templates")
	}
	if _, err := m.SetDefaultRuntimeRelease(context.Background(), reference, "v1.0.0"); err != nil {
		t.Fatal(err)
	}
	m.runtimeDefault = nil
	if err := m.loadRuntimeDefault(); err != nil {
		t.Fatalf("could not reload selected default: %v", err)
	}
	selected := record{}
	if err := m.applyRuntimeDefault(&selected); err != nil || selected.Runtime == nil ||
		selected.Runtime.Release.Reference != reference || selected.Runtime.SiteUID != m.siteUID {
		t.Fatalf("default was not assigned to a new environment: %v", err)
	}
	if got, err := m.DefaultRuntimeRelease(); err != nil || got == nil || got.Reference != reference {
		t.Fatalf("selected default not reported: %v", err)
	}
	request := validRequest(t)
	request.Slug = "new-site"
	created, err := m.Create(request)
	if err != nil || created.RuntimeReference != reference {
		t.Fatalf("new environment did not receive the default runtime: %v", err)
	}
	bundle, err := runtimerelease.ReadArchive(bytes.NewReader(runner.archive), "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := runtimerelease.Retain(m.root, reference, bundle)
	if err != nil {
		t.Fatal(err)
	}
	rec := record{Site: Site{Slug: "example-site", Environment: "development"}, Project: "aeris-example-site-012345abcdef",
		Runtime: &runtimeBinding{Release: snapshot, SiteUID: "1234", SiteGID: "1235"}}
	if err := os.Mkdir(filepath.Join(m.root, rec.Slug), 0700); err != nil {
		t.Fatal(err)
	}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	rec, err = m.readRecord(rec.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if rec.RuntimeVersion != manifest.Version || rec.RuntimeReference != reference || rec.MariaDBSeries != "10.11" {
		t.Fatal("site did not report its pinned runtime release")
	}
	expectedTemplate := filepath.Join(runtimerelease.TemplatesPath(m.root, snapshot), "compose.yaml")
	if args := m.siteComposeArgs(rec, "ps"); !contains(args, expectedTemplate) {
		t.Fatalf("compose did not use retained templates: %v", args)
	}
	env := strings.Join(m.environment(rec, Request{}), "\n") + "\n"
	if !strings.Contains(env, "AERIS_RUNTIME_DOCKERFILE=Dockerfile.aeris-runtime") ||
		!strings.Contains(env, "AERIS_MARIADB_IMAGE="+manifest.Images["mariadb"]) ||
		!strings.Contains(env, "SITE_UID=1234\n") || !strings.Contains(env, "SITE_GID=1235\n") ||
		!strings.Contains(env, "AERIS_WORDPRESS_IMAGE="+m.runtimeImage(rec)) {
		t.Fatal("runtime image selection is inconsistent")
	}
	filename := filepath.Join(runtimerelease.TemplatesPath(m.root, snapshot), "compose.yaml")
	if err := os.WriteFile(filename, []byte("modified"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.InspectRuntimeRelease(context.Background(), reference, "v1.0.0"); err == nil {
		t.Fatal("modified runtime snapshot accepted")
	}
	if _, err := m.readRecord(rec.Slug); err == nil {
		t.Fatal("site accepted a modified runtime snapshot")
	}
}
