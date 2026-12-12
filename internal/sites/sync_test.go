package sites

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSameWorkerThemeCopy(t *testing.T) {
	runner := &sshRunner{}
	m := newTestManager(t, runner)
	root := validRequest(t)
	root.ThemeSlug = "shared-theme"
	root.Environment = "production"
	*root.Resources = DefaultAllocation("production")
	if _, err := m.Create(root); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	theme := filepath.Join(m.root, root.Slug, "files", "public", "wp-content", "themes", root.ThemeSlug)
	if err := os.MkdirAll(filepath.Join(theme, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"style.css": "theme", ".env": "secret", ".git/config": "secret"} {
		if err := os.WriteFile(filepath.Join(theme, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(theme, "link")); err != nil {
		t.Fatal(err)
	}
	child := validRequest(t)
	child.Slug, child.ThemeSource, child.SourceSiteSlug, child.Environment = "stage", "site", root.Slug, "development"
	if _, err := m.Create(child); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	for _, name := range []string{".env", ".git", "link"} {
		if _, err := os.Lstat(filepath.Join(m.root, child.Slug, "seed-theme", name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("private or linked source copied: %s (%v)", name, err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(m.root, child.Slug, "seed-theme", "style.css")); err != nil || string(data) != "theme" {
		t.Fatalf("theme copy = %q, %v", data, err)
	}
	if err := m.Purge(root.Slug, root.Slug); !errors.Is(err, ErrConflict) {
		t.Fatalf("root deleted before child: %v", err)
	}
}

func TestManagedIngressMustBeReleasedBeforePurge(t *testing.T) {
	t.Setenv("AERIS_EXPERIMENTAL_PUBLIC_SITE_URLS", "true")
	m := newTestManager(t, &fakeRunner{})
	req := validRequest(t)
	req.PublicURL, req.ManagedIngress = "https://managed.example.test", true
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	if err := m.Purge(req.Slug, req.Slug); !errors.Is(err, ErrConflict) {
		t.Fatalf("purge accepted with ingress: %v", err)
	}
	if err := m.ReleaseManagedIngress(req.Slug, "other.example.test", true); !errors.Is(err, ErrInvalid) {
		t.Fatalf("wrong hostname accepted: %v", err)
	}
	if err := m.ReleaseManagedIngress(req.Slug, "managed.example.test", false); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unconfirmed release accepted: %v", err)
	}
	if err := m.ReleaseManagedIngress(req.Slug, "managed.example.test", true); err != nil {
		t.Fatal(err)
	}
	if err := m.Purge(req.Slug, req.Slug); err != nil {
		t.Fatal(err)
	}
}
