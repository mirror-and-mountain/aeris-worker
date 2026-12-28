package sites

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/apps"
)

type wordPressRunner struct {
	output   string
	err      error
	calls    int
	args     []string
	deadline bool
	input    []byte
	env      []string
}

func (r *wordPressRunner) RunInput(ctx context.Context, _ string, args, env []string, input io.Reader, output io.Writer) error {
	r.calls++
	r.args = append([]string(nil), args...)
	r.env = append([]string(nil), env...)
	r.input, _ = io.ReadAll(input)
	_, r.deadline = ctx.Deadline()
	if r.err != nil {
		return r.err
	}
	_, err := io.WriteString(output, r.output)
	return err
}

func TestCreateWordPressAdministrator(t *testing.T) {
	runner := &wordPressRunner{output: `{"status":"created"}`}
	m := newTestManager(t, runner)
	req := validRequest(t)
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	admin := WordPressAdministratorRequest{Username: "new-admin", Email: "new@example.test", Password: "secret-password-123"}
	if err := m.CreateWordPressAdministrator(req.Slug, admin); err != nil {
		t.Fatal(err)
	}
	var sent WordPressAdministratorRequest
	if err := json.Unmarshal(runner.input, &sent); err != nil || sent != admin {
		t.Fatal("administrator details were not passed through standard input")
	}
	if !runner.deadline || !contains(runner.args, appService) || !contains(runner.args, "--skip-plugins") ||
		strings.Contains(strings.Join(runner.args, " "), admin.Password) || strings.Contains(strings.Join(runner.env, " "), admin.Password) {
		t.Fatal("password was exposed in command arguments or environment, or command was not bounded")
	}
	data, err := os.ReadFile(filepath.Join(m.root, req.Slug, "site.json"))
	if err != nil || strings.Contains(string(data), admin.Password) {
		t.Fatal("administrator password was persisted")
	}
	for _, tc := range []struct {
		output string
		want   error
	}{
		{`{"status":"exists"}`, ErrWordPressUserExists},
		{`{"status":"invalid"}`, ErrInvalid},
	} {
		runner.output = tc.output
		if err := m.CreateWordPressAdministrator(req.Slug, admin); !errors.Is(err, tc.want) {
			t.Fatalf("output %s: %v", tc.output, err)
		}
	}
	runner.output = `{"status":"unexpected"}`
	if err := m.CreateWordPressAdministrator(req.Slug, admin); err == nil || !strings.Contains(err.Error(), "not confirmed") {
		t.Fatalf("unexpected output should be uncertain: %v", err)
	}
	runner.err = errors.New("secret-password-123")
	if err := m.CreateWordPressAdministrator(req.Slug, admin); err == nil || strings.Contains(err.Error(), admin.Password) {
		t.Fatal("command error exposed a password")
	}
	runner.err = nil
	calls := runner.calls
	for _, invalid := range []WordPressAdministratorRequest{
		{Username: "name", Email: "new@example.test", Password: "short"},
		{Username: "name\nother", Email: "new@example.test", Password: admin.Password},
		{Username: "name", Email: "invalid", Password: admin.Password},
	} {
		if err := m.CreateWordPressAdministrator(req.Slug, invalid); !errors.Is(err, ErrInvalid) || runner.calls != calls {
			t.Fatalf("invalid input accepted: %v", err)
		}
	}
	if _, err := m.Operate(req.Slug, "stop"); err != nil {
		t.Fatal(err)
	}
	if err := m.CreateWordPressAdministrator(req.Slug, admin); !errors.Is(err, ErrConflict) || runner.calls != calls {
		t.Fatalf("stopped site accepted administrator creation: %v", err)
	}
}

func (r *wordPressRunner) Run(ctx context.Context, _ string, args, _ []string, output io.Writer) error {
	if !contains(args, "eval") {
		return nil
	}
	r.calls++
	r.args = append([]string(nil), args...)
	_, r.deadline = ctx.Deadline()
	if r.err != nil {
		return r.err
	}
	_, err := io.WriteString(output, r.output)
	return err
}

func TestRefreshWordPressInformation(t *testing.T) {
	runner := &wordPressRunner{output: `{"title":"Updated title","url":"https://site.example.test/"}` + "\n"}
	m := newTestManager(t, runner)
	req := validRequest(t)
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	refreshed, err := m.RefreshWordPressInformation(req.Slug)
	if err != nil || refreshed.Title != "Updated title" || refreshed.URL != "https://site.example.test" || refreshed.Slug != req.Slug {
		t.Fatalf("refresh = %#v, %v", refreshed, err)
	}
	if !runner.deadline || !contains(runner.args, appService) || contains(runner.args, "test-db") || !contains(runner.args, "--path=/var/www/html/public") || !contains(runner.args, "--skip-plugins") || !contains(runner.args, "--skip-themes") {
		t.Fatalf("unexpected WordPress command or timeout: %v", runner.args)
	}
	stored, err := m.Get(req.Slug)
	if err != nil || stored.Title != refreshed.Title || stored.URL != refreshed.URL || stored.Slug != req.Slug {
		t.Fatalf("stored = %#v, %v", stored, err)
	}
	for _, invalid := range []string{`""`, `{"title":"Title","url":"javascript:alert(1)"}`,
		`{"title":"Title","url":"http://remote.example.test"}`,
		`{"title":"Title","url":"https://user:pass@remote.example.test"}`,
		`{"title":"Title","url":"https://site.example.test/subdirectory"}`,
		`{"title":"Title"}`,
		`{"title":"bad\ntitle","url":"https://site.example.test"}`,
		strings.Repeat("x", 4097), `not json`} {
		runner.output = invalid
		if _, err := m.RefreshWordPressInformation(req.Slug); err == nil {
			t.Fatalf("accepted invalid output %q", invalid[:min(len(invalid), 30)])
		}
		stored, err = m.Get(req.Slug)
		if err != nil || stored.Title != refreshed.Title || stored.URL != refreshed.URL {
			t.Fatalf("invalid output changed stored title: %#v, %v", stored, err)
		}
	}
	runner.err = errors.New("command failed")
	if _, err := m.RefreshWordPressInformation(req.Slug); err == nil {
		t.Fatal("accepted failed command")
	}
	if _, err := m.Operate(req.Slug, "stop"); err != nil {
		t.Fatal(err)
	}
	calls := runner.calls
	if _, err := m.RefreshWordPressInformation(req.Slug); !errors.Is(err, ErrConflict) || runner.calls != calls {
		t.Fatalf("stopped site refresh error = %v", err)
	}
}

func TestWordPressOperationsRequireApplicationCapabilities(t *testing.T) {
	runner := &wordPressRunner{output: `{"status":"created"}`}
	m := newTestManager(t, runner)
	req := validRequest(t)
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	apps.RegisterForTesting(t, apps.Definition{ID: apps.Meros, Label: "Meros (WP)", Database: "wordpress"})
	calls := runner.calls
	admin := WordPressAdministratorRequest{Username: "new-admin", Email: "new@example.test", Password: "secret-password-123"}
	checks := map[string]error{"administrator": m.CreateWordPressAdministrator(req.Slug, admin)}
	_, checks["refresh"] = m.RefreshWordPressInformation(req.Slug)
	_, checks["tables"] = m.SiteTables(req.Slug)
	req.Slug, req.ThemeSeed = "seeded-site", &ThemeSeedRequest{}
	_, checks["theme seed"] = m.Create(req)
	for name, err := range checks {
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "meros sites do not support") {
			t.Errorf("%s error = %v", name, err)
		}
	}
	if runner.calls != calls {
		t.Fatal("unsupported operations ran WordPress commands")
	}
}
