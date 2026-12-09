package sites

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func editorFixture(t *testing.T, m *Manager) record {
	t.Helper()
	m.checkEditorSSH = func(context.Context, record) error { return nil }
	rec := runtimeFixture(t, m, "ready")
	rec.Environment, rec.ThemeSlug = "development", "actual-theme"
	rec.Resources = DefaultAllocation(rec.Environment)
	if err := os.MkdirAll(filepath.Join(m.root, rec.Slug, "files", "public", "wp-content", "themes", rec.ThemeSlug), 0700); err != nil {
		t.Fatal(err)
	}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestEditorBrowserAvailabilityIsIndependentOfPreparation(t *testing.T) {
	for _, tc := range []struct {
		name, state, environment string
		gateway, available       bool
	}{
		{"stopped", "stopped", "development", true, true},
		{"starting", "starting", "development", true, true},
		{"desktop-only", "ready", "development", true, true},
		{"failed", "failed", "development", true, true},
		{"gateway-off", "stopped", "development", false, false},
		{"access-denied", "stopped", "staging", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestManager(t, &sshRunner{})
			rec := editorFixture(t, m)
			rec.Environment = tc.environment
			rec.Editor = editorRecord{State: tc.state, Generation: "workspace-without-browser"}
			if err := m.writeRecord(rec); err != nil {
				t.Fatal(err)
			}
			if tc.gateway {
				t.Setenv("AERIS_EDITOR_LISTEN", "127.0.0.1:0")
				t.Setenv("AERIS_EDITOR_PUBLIC_URL", "")
				if _, err := m.StartEditorGateway(); err != nil {
					t.Fatal(err)
				}
			}
			status, err := m.ThemeEditorStatus(rec.Slug)
			if err != nil || status.State != tc.state || status.BrowserAvailable != tc.available {
				t.Fatalf("availability confused with preparation: %#v %v", status, err)
			}
			if (status.BrowserUnavailableReason == nil) != tc.available {
				t.Fatalf("availability reason does not match capability: %#v", status)
			}
			if _, err := m.ThemeEditorBrowser(rec.Slug); !errors.Is(err, ErrConflict) {
				t.Fatalf("issued a ticket without a prepared browser backend: %v", err)
			}
		})
	}
}

func TestEditorDesktopMergesKeysAndStopPreservesUnopenedSSH(t *testing.T) {
	m := newTestManager(t, &sshRunner{})
	rec := editorFixture(t, m)
	first, second, automation := testPublicKey(t), testPublicKey(t), testPublicKey(t)
	if _, err := m.ConfigureSSH(rec.Slug, SSHRequest{PublicKeys: []string{first}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ConfigureAutomationSSH(rec.Slug, AutomationSSHRequest{PublicKey: automation}); err != nil {
		t.Fatal(err)
	}
	unopened, err := m.StopThemeEditor(rec.Slug)
	if err != nil || unopened.SSH == nil || !unopened.SSH.Enabled {
		t.Fatalf("unopened stop disturbed SSH: %#v %v", unopened, err)
	}
	status, err := m.ThemeEditorDesktop(rec.Slug, ThemeEditorDesktopRequest{PublicKey: second})
	if err != nil || status.State != "ready" || status.SSH == nil || !status.SSH.Enabled || status.ThemePath != "/var/www/html/public/wp-content/themes/actual-theme" {
		t.Fatalf("desktop: %#v %v", status, err)
	}
	if len(status.SSH.Fingerprints) != 3 {
		t.Fatalf("keys were replaced: %#v", status.SSH)
	}
	status, err = m.ThemeEditorDesktop(rec.Slug, ThemeEditorDesktopRequest{PublicKey: second})
	if err != nil || len(status.SSH.Fingerprints) != 3 {
		t.Fatalf("key merge is not idempotent: %#v %v", status, err)
	}
	// Closing an opened workspace must remain possible during an external recovery fence.
	m.syncRuns[groupRoot(rec)] = &portalSyncRun{}
	status, err = m.StopThemeEditor(rec.Slug)
	if err != nil || status.State != "stopped" {
		t.Fatalf("stop during fence: %#v %v", status, err)
	}
	delete(m.syncRuns, groupRoot(rec))
	rec, _ = m.readRecord(rec.Slug)
	if rec.SSH.State != "disabled" {
		t.Fatal("developer SSH sessions were not closed")
	}
	keys, _, err := m.userSSHKeys(rec)
	if err != nil || strings.Contains(string(keys), second) || !strings.Contains(string(keys), first) || rec.SSH.AutomationKey != automation || len(rec.Editor.PublicKeys) != 0 {
		t.Fatalf("stop did not preserve independent keys and revoke workspace keys: %v", err)
	}
	replacement := testPublicKey(t)
	status, err = m.ThemeEditorDesktop(rec.Slug, ThemeEditorDesktopRequest{PublicKey: replacement})
	if err != nil || status.SSH == nil || len(status.SSH.Fingerprints) != 3 {
		t.Fatalf("reopened workspace: %#v %v", status, err)
	}
	authorized, err := os.ReadFile(filepath.Join(m.root, rec.Slug, "ssh", "authorized_keys"))
	if err != nil || strings.Contains(string(authorized), second) || !strings.Contains(string(authorized), replacement) {
		t.Fatalf("old workspace key regained access: %s %v", authorized, err)
	}
}

func TestEditorFencesAndDevelopmentOnly(t *testing.T) {
	m := newTestManager(t, &sshRunner{})
	rec := editorFixture(t, m)
	for _, environment := range []string{"", "staging", "production"} {
		rec.Environment = environment
		if err := m.writeRecord(rec); err != nil {
			t.Fatal(err)
		}
		if _, err := m.StartThemeEditor(rec.Slug); !errors.Is(err, ErrConflict) {
			t.Fatalf("accepted %q environment: %v", environment, err)
		}
		if _, err := m.ThemeEditorDesktop(rec.Slug, ThemeEditorDesktopRequest{PublicKey: testPublicKey(t)}); !errors.Is(err, ErrConflict) {
			t.Fatalf("desktop accepted %q: %v", environment, err)
		}
	}
	rec.Environment = "development"
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	m.syncRuns[rec.Slug] = &portalSyncRun{}
	if _, err := m.StartThemeEditor(rec.Slug); !errors.Is(err, ErrConflict) {
		t.Fatalf("sync fence ignored: %v", err)
	}
	delete(m.syncRuns, rec.Slug)
	if _, err := m.StartThemeEditor(rec.Slug); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"stop", "remove", "start"} {
		if _, err := m.Operate(rec.Slug, action); !errors.Is(err, ErrConflict) {
			t.Fatalf("%s bypassed editor fence: %v", action, err)
		}
	}
	if err := m.Purge(rec.Slug, rec.Slug); !errors.Is(err, ErrConflict) {
		t.Fatalf("purge bypassed fence: %v", err)
	}
	if _, err := m.ConfigureSSH(rec.Slug, SSHRequest{PublicKeys: []string{testPublicKey(t)}}); !errors.Is(err, ErrConflict) {
		t.Fatalf("raw SSH bypassed editor: %v", err)
	}
	if _, err := m.StartBackup(rec.Slug, "12345678-1234-4234-8234-123456789abc"); !errors.Is(err, ErrConflict) {
		t.Fatalf("backup bypassed fence: %v", err)
	}
	if _, err := m.ConfigureEnvironments(rec.Slug, EnvironmentConfigRequest{SyncTemplates: []byte("{}")}); !errors.Is(err, ErrConflict) {
		t.Fatalf("group mutation bypassed fence: %v", err)
	}
	if busy, err := m.UpdateBusy(); err != nil || !busy {
		t.Fatalf("update did not detect editor: %v %v", busy, err)
	}
	if err := m.recoverEditors(); err != nil {
		t.Fatal(err)
	}
	status, err := m.ThemeEditorStatus(rec.Slug)
	if err != nil || status.State != "failed" || status.Error == nil {
		t.Fatalf("restart falsely resumed editor: %#v %v", status, err)
	}
	if _, err := m.StartThemeEditor(rec.Slug); !errors.Is(err, ErrConflict) {
		t.Fatalf("failed editor reopened without stop: %v", err)
	}
}

func TestEditorRejectsStoppedRuntimeAndSymlinkTheme(t *testing.T) {
	runner := &runtimeRunner{output: `[]`}
	m := newTestManager(t, runner)
	rec := editorFixture(t, m)
	if _, err := m.StartThemeEditor(rec.Slug); !errors.Is(err, ErrConflict) {
		t.Fatalf("saved ready trusted: %v", err)
	}
	runner.output = healthyRuntimeJSON
	rec.Status = "ready"
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(m.root, rec.Slug, "files", "public", "wp-content", "themes", rec.ThemeSlug)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(m.root, path); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartThemeEditor(rec.Slug); !errors.Is(err, ErrConflict) {
		t.Fatalf("symlink accepted: %v", err)
	}
}

func TestEditorGatewayTicketsIsolationAndCredentialStripping(t *testing.T) {
	m := newTestManager(t, &sshRunner{})
	rec := editorFixture(t, m)
	rec.Editor = editorRecord{State: "ready", Generation: "test-generation", Port: 12345}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "code-server-session=private" || r.Header.Get("Authorization") != "" {
			t.Error("backend credential was not isolated from browser headers")
		}
		w.Header().Set("Set-Cookie", "code-server-session=private; Path=/")
		_, _ = io.WriteString(w, r.URL.Path)
	}))
	defer backend.Close()
	target, _ := url.Parse(backend.URL)
	m.editorBackends[rec.Slug] = editorBackend{url: target, cookie: "code-server-session=private", generation: rec.Editor.Generation}
	t.Setenv("AERIS_EDITOR_LISTEN", "127.0.0.1:0")
	if _, err := m.StartEditorGateway(); err != nil {
		t.Fatal(err)
	}
	g := m.editor
	session, err := m.ThemeEditorBrowser(rec.Slug)
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string, cookies []*http.Cookie, origin string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, g.publicURL.String()+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", origin)
		req.Header.Set("Authorization", "Bearer must-not-reach-backend")
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		res := httptest.NewRecorder()
		g.ServeHTTP(res, req)
		return res
	}
	prefix := "/editor/" + rec.Slug + "/"
	if res := call("GET", prefix+"asset.js", "", nil, ""); res.Code != 401 {
		t.Fatalf("unprotected asset: %d", res.Code)
	}
	if res := call("GET", prefix+"bootstrap?ticket="+session.Ticket, "", nil, ""); res.Code != 405 {
		t.Fatalf("query credential accepted: %d", res.Code)
	}
	res := call("POST", prefix+"bootstrap", "ticket="+session.Ticket, nil, "")
	if res.Code != 303 || strings.Contains(res.Header().Get("Location"), session.Ticket) ||
		!strings.Contains(res.Header().Get("Location"), url.QueryEscape(themePath(rec))) {
		t.Fatalf("bootstrap: %d %v", res.Code, res.Header())
	}
	cookies := res.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].Path != prefix || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("unsafe cookies: %#v", cookies)
	}
	if res := call("POST", prefix+"bootstrap", "ticket="+session.Ticket, nil, ""); res.Code != 401 {
		t.Fatalf("ticket replay: %d", res.Code)
	}
	res = call("GET", prefix+"asset.js", "", cookies, "")
	if res.Code != 200 || res.Body.String() != "/asset.js" || res.Header().Get("Set-Cookie") != "" ||
		res.Header().Get("Content-Security-Policy") != "frame-ancestors 'self'" {
		t.Fatalf("asset proxy: %d %v %s", res.Code, res.Header(), res.Body.String())
	}
	if res := call("GET", "/editor/another-site/asset.js", "", cookies, ""); res.Code != 401 {
		t.Fatalf("cross-site cookie accepted: %d", res.Code)
	}
	if res := call("POST", prefix+"write", "", cookies, "https://evil.example"); res.Code != 403 {
		t.Fatalf("cross-origin write accepted: %d", res.Code)
	}
	for _, origin := range []string{"", "https://evil.example"} {
		req := httptest.NewRequest("GET", g.publicURL.String()+prefix+"socket", nil)
		req.AddCookie(cookies[0])
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Origin", origin)
		res := httptest.NewRecorder()
		g.ServeHTTP(res, req)
		if res.Code != 403 {
			t.Fatalf("WebSocket accepted invalid origin %q: %d", origin, res.Code)
		}
	}
	for _, path := range []string{"proxy/3000/", "absproxy/3000/", "login", "../another-site/"} {
		if res := call("GET", prefix+path, "", cookies, ""); res.Code != 404 {
			t.Fatalf("unsafe path %q: %d", path, res.Code)
		}
	}
	expired, err := m.ThemeEditorBrowser(rec.Slug)
	if err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	key := sha256.Sum256([]byte(expired.Ticket))
	grant := g.tickets[key]
	grant.expires = time.Now().Add(-time.Second)
	g.tickets[key] = grant
	g.mu.Unlock()
	if res := call("POST", prefix+"bootstrap", "ticket="+expired.Ticket, nil, ""); res.Code != 401 {
		t.Fatalf("expired ticket accepted: %d", res.Code)
	}
	if _, err := m.StopThemeEditor(rec.Slug); err != nil {
		t.Fatal(err)
	}
	if res := call("GET", prefix+"asset.js", "", cookies, ""); res.Code != 401 {
		t.Fatalf("stop did not revoke session: %d", res.Code)
	}
}

func TestEditorGatewayConfiguration(t *testing.T) {
	for _, tc := range []struct{ listen, public string }{
		{"0.0.0.0:0", "https://editor.example"},
		{"127.0.0.1:0", "http://editor.example"},
		{"127.0.0.1:0", "https://editor.example/prefix"},
		{"127.0.0.1:0", "https://user:password@editor.example"},
		{"127.0.0.1:0", "https://editor.example?ticket=x"},
		{"127.0.0.1:0", "https://editor.example?"},
		{"127.0.0.1:0", "https://editor.example#"},
		{"127.0.0.1:0", "https://editor.example:"},
	} {
		m := newTestManager(t, &fakeRunner{})
		t.Setenv("AERIS_EDITOR_LISTEN", tc.listen)
		t.Setenv("AERIS_EDITOR_PUBLIC_URL", tc.public)
		if _, err := m.StartEditorGateway(); err == nil {
			t.Fatalf("accepted unsafe gateway config: %#v", tc)
		}
	}
}

func TestEditorBackendRequiresAuthenticatedReadiness(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" && r.Method == "POST" {
			if err := r.ParseForm(); err != nil || r.PostForm.Get("password") != "private-password" {
				t.Error("missing backend credential")
			}

			http.SetCookie(w, &http.Cookie{Name: "code-server-session", Value: "secret"})
			w.WriteHeader(302)
			return
		}
		if r.Header.Get("Cookie") != "code-server-session=secret" {
			w.WriteHeader(401)
			return
		}
		w.WriteHeader(200)
	}))
	defer backend.Close()
	target, _ := url.Parse(backend.URL)
	_, port, _ := strings.Cut(target.Host, ":")
	var rec record
	rec.Editor.Port, _ = strconv.Atoi(port)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := loginEditor(ctx, rec, "private-password")
	if err != nil || got.cookie != "code-server-session=secret" {
		t.Fatalf("login: %#v %v", got, err)
	}
	if editorHealthy(ctx, editorBackend{url: target}) {
		t.Fatal("unauthenticated backend considered ready")
	}
}

func TestEditorHealthRetryAfterTimeout(t *testing.T) {
	var requests atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()
	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	if !editorHealthyWithRetry(context.Background(), "test-site", editorBackend{url: target}) || requests.Load() != 2 {
		t.Fatal("editor did not recover from a timed-out health check")
	}
}

type cancellingEditorRunner struct {
	sshRunner
	started chan struct{}
}

func (r *cancellingEditorRunner) Run(ctx context.Context, engine string, args, env []string, out io.Writer) error {
	if contains(args, "editor") && contains(args, "up") {
		close(r.started)
		<-ctx.Done()
		return ctx.Err()
	}
	return r.sshRunner.Run(ctx, engine, args, env, out)
}

func TestEditorStopCancelsPreparation(t *testing.T) {
	runner := &cancellingEditorRunner{started: make(chan struct{})}
	m := newTestManager(t, runner)
	rec := editorFixture(t, m)
	t.Setenv("AERIS_EDITOR_LISTEN", "127.0.0.1:0")
	if _, err := m.StartEditorGateway(); err != nil {
		t.Fatal(err)
	}
	status, err := m.StartThemeEditor(rec.Slug)
	if err != nil || status.State != "starting" {
		t.Fatalf("start: %#v %v", status, err)
	}
	<-runner.started
	status, err = m.StopThemeEditor(rec.Slug)
	if err != nil || status.State != "stopped" {
		t.Fatalf("cancel preparation: %#v %v", status, err)
	}
	m.jobs.Wait()
	saved, err := m.readRecord(rec.Slug)
	if err != nil || saved.Editor.State != "stopped" {
		t.Fatalf("cancelled preparation resurrected editor: %#v %v", saved, err)
	}
}

func TestEditorDesktopHostValidation(t *testing.T) {
	for _, host := range []string{"localhost", "worker.example", "WORKER", "127.0.0.1", "::1", "2001:db8::1"} {
		if !validEditorSSHHost(host) {
			t.Errorf("rejected valid host %q", host)
		}
	}
	for _, host := range []string{"", "[::1]", "https://worker.example", "worker:22", "worker\nProxyCommand bad", "worker#comment", "-worker", "worker..example", strings.Repeat("a", 64) + ".example"} {
		if validEditorSSHHost(host) {
			t.Errorf("accepted unsafe host %q", host)
		}
	}
}
