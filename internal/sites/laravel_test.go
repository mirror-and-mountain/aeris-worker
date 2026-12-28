package sites

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/backup"
)

func laravelRequest(t *testing.T) Request {
	t.Helper()
	req := validRequest(t)
	req.Application, req.AdminUser, req.AdminEmail, req.AdminPassword = "laravel", "", "", ""
	return req
}

func TestApplicationsValidateAdministratorsAndSources(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	withAdmin := laravelRequest(t)
	withAdmin.AdminUser = "admin"
	seeded := laravelRequest(t)
	seeded.Source = "seed"
	merosWithoutAdmin := validRequest(t)
	merosWithoutAdmin.AdminPassword = ""
	for name, req := range map[string]Request{"laravel admin": withAdmin, "laravel seed": seeded, "meros without admin": merosWithoutAdmin} {
		if _, err := m.Create(req); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s error = %v", name, err)
		}
	}
	if _, err := m.Create(laravelRequest(t)); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
}

func TestEnvironmentUsesApplicationLayoutAndVariables(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	laravel := record{Site: Site{Application: "laravel", Slug: "laravel-site", Environment: "staging"}}
	meros := record{Site: Site{Application: "meros", Slug: "meros-site", Environment: "staging"}}
	laravelEnv, merosEnv := m.environment(laravel, Request{}), m.environment(meros, Request{})
	for _, want := range []string{
		"SITE_WORKSPACE_TARGET=/var/www/html", "SITE_WORKSPACE_PATH=" + filepath.Join(m.root, "laravel-site", "files"),
		"LARAVEL_APP_ENV=staging", "LARAVEL_APP_DEBUG=false", "SITE_SOURCE=composer",
	} {
		if !slices.Contains(laravelEnv, want) {
			t.Errorf("Laravel environment lacks %s", want)
		}
	}
	for _, want := range []string{"SITE_WORKSPACE_TARGET=/var/www/html/public", "SITE_WORKSPACE_PATH=" + filepath.Join(m.root, "meros-site", "files", "public")} {
		if !slices.Contains(merosEnv, want) {
			t.Errorf("Meros environment lacks %s", want)
		}
	}
	for _, value := range merosEnv {
		if strings.HasPrefix(value, "LARAVEL_") {
			t.Errorf("Meros environment has %s", value)
		}
	}
}

func TestLaravelAddressUpdateRecreatesRuntimeWithoutWordPress(t *testing.T) {
	runner := &fakeRunner{}
	m := newTestManager(t, runner)
	req := laravelRequest(t)
	req.PublicURL = "https://old.example.test"
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	calls := len(runner.args)
	site, err := m.UpdateAddress(req.Slug, req.PublicURL, "https://new.example.test")
	if err != nil || site.URL != "https://new.example.test" || site.Status != "ready" {
		t.Fatalf("address update = %#v, %v", site, err)
	}
	recreated := false
	for i, args := range runner.args[calls:] {
		if contains(args, "wp") || contains(args, "search-replace") {
			t.Fatalf("Laravel address update ran WordPress: %v", args)
		}
		if contains(args, "up") && contains(args, appService) && slices.Contains(runner.envs[calls+i], "SITE_URL=https://new.example.test") {
			recreated = true
		}
	}
	if !recreated {
		t.Fatal("Laravel runtime was not recreated with the new URL")
	}
	if again, err := m.UpdateAddress(req.Slug, req.PublicURL, "https://new.example.test"); err != nil || again.URL != site.URL {
		t.Fatalf("retry = %#v, %v", again, err)
	}
}

func TestPrepareRestoreFilesKeepsLaravelCodeAndDropsSiteLocalFiles(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	req := laravelRequest(t)
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	rec, err := m.lifecycleRecord(req.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.root, req.Slug, "files", ".env"), []byte("APP_KEY=destination\nAPP_NAME=Destination\n"), 0600); err != nil {
		t.Fatal(err)
	}
	stage := t.TempDir()
	files := filepath.Join(stage, "files")
	for name, content := range map[string]string{
		".env": "APP_KEY=base64:source\n", "artisan": "php", "app/Models/User.php": "<?php",
		"vendor/autoload.php": "<?php", "bootstrap/cache/config.php": "<?php", "bootstrap/cache/packages.php": "<?php",
		".laravel-setup-lock/pid": "1", "public/hot": "http://localhost", "app/.env.testing": "secret", ".env.example": "APP_NAME=",
	} {
		path := filepath.Join(files, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.prepareRestoreFiles(context.Background(), rec, stage, backup.Manifest{}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".env.example", "artisan", "app/Models/User.php", "vendor/autoload.php", "bootstrap/cache/packages.php"} {
		if _, err := os.Stat(filepath.Join(files, filepath.FromSlash(name))); err != nil {
			t.Errorf("restore dropped %s: %v", name, err)
		}
	}
	for _, name := range []string{"bootstrap/cache/config.php", ".laravel-setup-lock", "public/hot", "app/.env.testing", "public/wp-config.php"} {
		if _, err := os.Lstat(filepath.Join(files, filepath.FromSlash(name))); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("restore kept %s: %v", name, err)
		}
	}
	env, err := os.ReadFile(filepath.Join(files, ".env"))
	if err != nil || string(env) != "APP_NAME=Destination\nAPP_KEY=base64:source\n" {
		t.Fatalf("restored environment = %q, %v", env, err)
	}
}

func TestCodeCopyExcludesSecretsAndAnchoredPaths(t *testing.T) {
	copier := codeCopy{excludes: []string{"/vendor", "/public/hot", ".meros-sync"}}
	for relative, want := range map[string]bool{
		"vendor": true, "app/vendor": false, "public/hot": true, "public/hot.css": false,
		".git": true, "app/.git": true, ".env": true, ".env.production": true, ".env.example": false,
		"nested/.meros-sync": true, "artisan": false,
	} {
		if got := copier.excluded(relative); got != want {
			t.Errorf("excluded(%q) = %t, want %t", relative, got, want)
		}
	}
}
