package sites

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

type addressRunner struct {
	fakeRunner
	home, siteURL string
	failMutation  bool
	backups       int
}

func (r *addressRunner) Run(ctx context.Context, engine string, args, env []string, out io.Writer) error {
	if err := r.fakeRunner.Run(ctx, engine, args, env, out); err != nil {
		return err
	}
	if contains(args, "option") && contains(args, "get") {
		if contains(args, "home") {
			_, _ = io.WriteString(out, r.home)
		} else {
			_, _ = io.WriteString(out, r.siteURL)
		}
	}
	if contains(args, "search-replace") {
		if r.failMutation {
			return errors.New("search failed")
		}
		for i, arg := range args {
			if arg == "search-replace" {
				r.home, r.siteURL = args[i+2], args[i+2]
				break
			}
		}
	}
	return nil
}

func (r *addressRunner) RunSplit(_ context.Context, _ string, _, _ []string, stdout, _ io.Writer) error {
	r.backups++
	_, err := io.WriteString(stdout, "disposable sql backup")
	return err
}

func TestAddressUpdateBacksUpVerifiesAndSupportsRetry(t *testing.T) {
	t.Setenv("AERIS_EXPERIMENTAL_PUBLIC_SITE_URLS", "true")
	runner := &addressRunner{}
	m := newTestManager(t, runner)
	req := validRequest(t)
	req.PublicURL = "https://old.example.test"
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	runner.home, runner.siteURL = req.PublicURL, req.PublicURL
	newURL := "https://new.example.test"
	if _, err := m.UpdateWordPressAddress(req.Slug, "https://wrong.example.test", newURL); !errors.Is(err, ErrConflict) || runner.backups != 0 {
		t.Fatalf("stale update accepted: %v", err)
	}
	site, err := m.UpdateWordPressAddress(req.Slug, req.PublicURL, newURL)
	if err != nil || site.URL != newURL || runner.backups != 1 {
		t.Fatalf("address update = %#v %v", site, err)
	}
	if _, err := m.UpdateWordPressAddress(req.Slug, req.PublicURL, newURL); err != nil || runner.backups != 1 {
		t.Fatalf("idempotent retry: %v", err)
	}
	backups, err := os.ReadDir(filepath.Join(m.root, req.Slug, "address-backups"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("backup missing: %v", err)
	}
	info, err := backups[0].Info()
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("backup permissions: %v", err)
	}
	runner.failMutation = true
	if _, err := m.UpdateWordPressAddress(req.Slug, newURL, "https://third.example.test"); !errors.Is(err, ErrAddressPartial) {
		t.Fatalf("partial update not surfaced: %v", err)
	}
	site, err = m.Get(req.Slug)
	if err != nil || site.Status != "failed" || site.URL != newURL {
		t.Fatalf("partial update state = %#v %v", site, err)
	}
}
