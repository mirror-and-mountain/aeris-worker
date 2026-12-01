package sites

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

type wordPressRunner struct {
	output   string
	err      error
	calls    int
	args     []string
	deadline bool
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
	if !runner.deadline || !contains(runner.args, "wordpress") || contains(runner.args, "dev-tools") || !contains(runner.args, "--path=/var/www/html/public") || !contains(runner.args, "--skip-plugins") || !contains(runner.args, "--skip-themes") {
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
